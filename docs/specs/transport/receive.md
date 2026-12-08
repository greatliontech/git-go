# Serving pushes

The host supplies narrow object and reference capabilities (object reading,
object persistence and/or optional pack publication, reference reading,
reference scanning, and reference updating, plus optional shallow-boundary
store and checked-out-worktree relational guards, without requiring an
assembled repository beyond narrow object, reference, and checked-out-worktree
views), a [served view](upload.md) and policy. Receive-pack serving
owns the sequence from receipt through
reporting over the [protocol](protocol.md); [carriers](carriers.md) route
and authenticate before calling it. Object authority and reference-write
permission are separate: a new name has no existing place in the served
view.

[Operations](../contracts/operations.md) govern guarantees and events.
Objects enter through [pack receipt](../object/packs.md) into an inbound
quarantine store ([stores](../object/store.md)) before
publication/migration precedes a [repository batch](../repository/assembly.md),
whose expectations and history follow [references](../references/store.md) and
[reference history](../references/reflog.md).

## Terminology

**push command** (term): a client's old id, new id and reference name;
the null old id requests creation and the null new id deletion.

**name policy** (term): the host function deciding whether a supplied
name may be written for the requested change, irrespective of whether
a reference exists under that name.

**push verdict** (term): the host function over the whole checked
push, returning acceptance or rejection with a reason for the push
or for individual commands.

**pre-commit policy hook** (term): an optional server-mandated
all-or-nothing policy callback receiving the checked commands, ordered
push options, parsed and verified push certificate evidence, and the
quarantine composite object reader, rejecting the entire push before
object publication on any command or policy refusal and requiring all
admitted ordinary updates to commit in one atomic reference batch even
when the client did not select `atomic`.

**pack publisher** (term): an optional narrow object-store capability
accepting a verified, thin-completed `.pack` and `.idx` pair produced
during quarantine ingestion and publishing that pack atomically into the
target object store without re-deflating individual objects through
individual object persistence.

**new objects of a command** (term): objects reachable from that
command's new value minus the reachable objects of its old value,
with the excluded set clipped to the served view; for a creation the
excluded roots are a host-selected baseline instead of an old value.
A deletion has an empty new-object set.

**push certificate** (term): the exact signed payload and detached
signature accompanying commands and options in the protocol's
certificate envelope, with parsed metadata and signature format.

**nonce status** (term): the result OK, BAD, MISSING, SLOP or
UNSOLICITED of checking a certificate's nonce against the issued
challenge and the host's repository identity, secret, time and slop.

**push record** (term): the immutable record of received commands,
their resolved names and coalescing, checks and verdicts, certificate
and nonce evidence, options, received sizes and object sets, publish
and batch outcomes, notifications and report delivery.

**notification function** (term): a host function called after
reference updates with their actual outcomes; its failure is recorded
but cannot reverse or reject those outcomes.

**push takeover** (term): a host function executing selected checked
commands instead of the ordinary reference updater, returning
per-command
acceptance, rejection or fall-through and actual destination metadata.

**Git quarantine environment** (term): a Git-readable private object
directory supplied as both GIT_OBJECT_DIRECTORY and GIT_QUARANTINE_PATH,
with GIT_ALTERNATE_OBJECT_DIRECTORIES naming the real object directory
and its admitted alternates, readable beneath the private objects;
Git reference writes in this environment are forbidden.

**push rejected** (term): the error kind whose cause is one or more
push commands being refused, carrying every command's per-command outcome
and specific rejection cause.

**name refused** (term): the error kind whose cause is name policy
denying an original or resolved command name, carrying that command.

**verdict rejected** (term): the error kind whose cause is the host
verdict or server-mandated pre-commit policy hook rejecting the whole push
or a command, carrying its reason and the commands affected.

**push hook refused** (term): the error kind whose cause is a
pre-receive, update or proc-receive hook failing, a missing required
proc-receive hook, invalid hook protocol or required hook object access
being unavailable, carrying the hook role, failure and captured output.

**nonce bad** (term): the error kind whose cause is a supplied nonce
acceptance rule rejecting the certificate's nonce status, carrying
that status and the measured time difference.

**certificate mismatch** (term): the error kind whose cause is a
command outside the certificate or separately transmitted options
unequal to its certified ordered options; it is the specific cause
carried by the protocol error that rejects that request.

> Hook refused in the commit contract names only commit and rebase
> hooks. Push hook refused is distinct rather than extending that
> term's cause implicitly. Nonce status alone is evidence, not a
> cryptographic verdict or an automatic policy rejection.

## Inputs and advertisement

**REQ-receive-pack-inputs** (structural): Serving MUST accept narrow
object-reading, object-persistence and/or pack-publication,
reference-reading, reference-scanning, and reference-updating capabilities (plus
optional shallow-boundary store and checked-out-worktree source
capabilities, without requiring an assembled repository,
whose object, reference, and checked-out-worktree views
supply them), taking the served view,
conversation and service request, id and name policies, host verdict
and/or pre-commit policy hook, creation baselines, membership bounds and
optional membership provider, notification function, feature offers,
finite wire and receipt bounds, history identity and time, shallow
permission, atomicity requirement, loose unpack limit, certificate and
nonce inputs, cancellation signal, optional push takeover with selection
rules, and optional event sink as pure typed values with plain scalar
toggles and bounds (REQ-architecture-plain-options) paired with explicit
default-options constructors.

**REQ-receive-pack-format** (behavior): Serving MUST use only the repository's
storage hash format for advertised ids, commands, certificates and
received packs, rejecting a compatibility-format selection with
format mismatch without implicit translation of wire objects.

**REQ-receive-pack-one-call** (behavior): A call MUST handle one advertisement
or one push, keeping no state between round-based calls beyond the
repository and values explicitly supplied by the host.

**REQ-receive-pack-advertise** (behavior): Advertisement MUST contain only the
served view's references and the enabled receive capabilities,
without peeled tag records or borrowed-store .have ids outside the
served view, including under anything-in-store policy.

**REQ-receive-pack-offers** (invariant): Feature offers MUST reflect actual
support for deletions, atomic command acceptance, push options,
certificates, shallow changes and delta forms, with atomic denoting
whole-batch checks rather than stronger crash guarantees than the
reference layout provides.

**REQ-receive-pack-no-fetch** (invariant): Serving MUST fetch no object on a
miss during receipt, checking, verdict evaluation or publication.

## Receipt and built-in checks

**REQ-receive-pack-sequence** (invariant): A nonempty push MUST pass through
bounded receipt, built-in checks and name resolution, command
coalescing, one host verdict, optional pre-commit policy hook,
publication, optional takeover, ordinary reference updates, notification
and reporting in that order, with failure preventing later changing
phases except eligible commands of a non-atomic push, whose unselected
ordinary updates proceed despite takeover rejection or failure.

**REQ-receive-pack-empty** (behavior): A flush-only empty push MUST succeed,
subject to opening errors, wire limits and cancellation, without a
verdict, hook, quarantine publication, reference update, notification or
status report.

**REQ-receive-pack-quarantine** (behavior): Pack receipt MUST use a fresh inbound
quarantine store with validated admission under explicit input-byte and
reconstructed-object-size limits,
retaining no newly received object visible outside that quarantine store
before publication.

**REQ-receive-pack-bounds** (behavior): Command, option, certificate, shallow,
round, request-byte and idle bounds MUST use protocol accounting,
with exhaustion reported as protocol error; pack-byte and object-size
bounds retain pack limit exceeded and its receipt data.

**REQ-receive-pack-command-check** (behavior): Built-in validation MUST reject
malformed commands as protocol error for the whole request before
any host verdict or publication, including invalid wire names,
invalid ids and a command with both old and new null.

**REQ-receive-pack-name-check** (behavior): Name policy MUST be asked for every
original command name before existence-dependent refusal, and for
its resolved destination before verdict or update, with denial
reported identically whether a hidden reference exists or not.

**REQ-receive-pack-resolve** (behavior): Each admitted command MUST resolve its
name under the reference contract before the verdict, retaining the
original name, every symbolic hop and the final destination, with
an unborn final name treated as a creation destination.

**REQ-receive-pack-target** (behavior): A non-deletion command MUST have a
present new target of the type the resolved reference requires,
read through the quarantine composite reader, refusing that command for an absent or
wrong-type target without making a branch point to a non-commit.

**REQ-receive-pack-unsent-target** (behavior): A new target not physically
represented in the received pack MUST be held and reachable from the
served view at either view-restricted level, or held at
anything-in-store level, with an inadmissible target refused for that
command and no hidden-existence distinction sent to the client.

**REQ-receive-pack-target-closure** (behavior): Each new target's required
reachable closure MUST be checked for readable, present, correctly
typed objects through the quarantine composite reader, with a failure confined to that
command unless a pushed object's own link fails, and with only
explicitly admitted shallow cuts excusing missing parents.

**REQ-receive-pack-links** (invariant): Every object represented in the pushed
pack MUST have readable, correctly typed and complete object links,
including objects no accepted command reaches and copies already
held by the repository, using pack receipt's reported entry ids and
types rather than the quarantine store's staged set, subject only to admitted
shallow exemptions.

**REQ-receive-pack-link-authority** (invariant): Every non-exempt link from a
pushed object to an object not physically represented in the pack
MUST name an object reachable from the served view at both within-view
and tips-only levels, or a held object at anything-in-store level,
with tips-only restricting fetch wants and object-info ids rather
than object links.

**REQ-receive-pack-exact-membership** (behavior): Push membership checks at
either view-restricted level, including external bases and link targets,
MUST use exact proof under the shared membership contract without requiring
an accelerator, permitting ancestor-tree evidence or complete view traversal
within one aggregate budget, with inconclusive required proof preventing the
dependent receipt, publication or reference change and retaining membership
unavailable rather than reporting established non-membership.

**REQ-receive-pack-thin-base** (invariant): Serving MUST supply pack receipt with
base admission requiring view reachability at both view-restricted
levels or presence at anything-in-store level before any external
base is read, retaining base refused on denial and the reported
external base ids separately from received entry ids, with bases
derivable inside the pack resolved there by the receipt contract.

**REQ-receive-pack-integrity-fixed** (invariant): Host policy MUST NOT bypass
command validity, target typing, pack verification or the built-in
link checks, nor treat a pushed pack as promisor-marked to excuse
missing content.

**REQ-receive-pack-whole-failure** (behavior): A malformed request, failed pack
receipt or failed link check on any pushed object MUST reject every
command and discard the quarantine store before publication.

**REQ-receive-pack-command-failure** (behavior): A target, name, expectation,
alias conflict or per-command verdict failure MUST refuse only its
coalesced command group in a non-atomic push, leaving unrelated
eligible commands able to proceed.

**REQ-receive-pack-alias-equal** (behavior): Commands resolving to one final
reference with equal old and new ids MUST become one update, with
each original command retaining its identity for policy and reporting.

**REQ-receive-pack-alias-different** (behavior): Commands resolving to one final
reference with different old or new ids MUST all be refused with a
per-command inconsistent-change cause before publication.

**REQ-receive-pack-alias-denied** (invariant): A refusal of any command in a
coalesced group MUST refuse its shared update, never report another
member successful when the reference did not move.

## Shallow input

**REQ-receive-pack-shallow-authority** (behavior, refines
REQ-upload-pack-shallow-declaration): Push shallow declarations MUST follow
the shared serving rule after receipt, ignoring absent or inadmissible
ids and admitting received commits, held commits reachable from the
view at either view-restricted level, or held commits at
anything-in-store level, without granting access to hidden held
parents at view-restricted levels or exempting any tree, blob or tag
link.

**REQ-receive-pack-shallow-permission** (behavior): A command requiring a new
repository shallow boundary MUST be refused when shallow updates
are disabled, without changing the existing boundary.

**REQ-receive-pack-shallow-checks** (invariant): An admitted shallow exemption
MUST excuse only an absent parent of a declared boundary commit,
never a held parent outside link authority or a missing promised tree
or blob in the pushed closure.

**REQ-receive-pack-shallow-publish** (behavior): An accepted shallow change MUST
compose object promotion (via pack publication or individual object persistence
from quarantine) with shallow-boundary update on the shallow-boundary store
using the observed
boundary as its expectation and the validated replacement boundary, preserving
its atomic or per-phase guarantee and reporting any intermediate state.

## Verdict and object sets

**REQ-receive-pack-verdict-once** (behavior): After a nonempty push's
whole-request checks pass, the host verdict MUST be invoked exactly
once for the whole push, including command-local built-in refusals as
immutable input, without calling it again after publication or a lost
reference expectation.

**REQ-receive-pack-verdict-input** (behavior): The verdict MUST receive original
and resolved commands, their checks and coalescing, the certificate
split and nonce evidence, ordered push options, the quarantine composite reader as a
readable source, the three object sets below and cancellation.

**REQ-receive-pack-new-per-command** (behavior): Each command's new-object
query MUST compute exact positive reachability minus its own
view-clipped excluded closure, independent of what other references
already reach and without native lower-bound object subtraction.

**REQ-receive-pack-creation-baseline** (behavior): A creation's excluded roots
MUST be the existing reference histories the host explicitly supplies
for that resolved destination, clipped to the served view, with an
empty baseline when none is supplied.

**REQ-receive-pack-new-repository** (behavior): The separately named set of
objects new to the repository MUST contain objects reachable from
the commands' non-null new values through the quarantine composite reader and not
reachable from any existing repository reference in the pre-update
reference values supplied to the check, without substituting it for
any command's new-object set.

**REQ-receive-pack-arrived** (behavior): The physically arrived set MUST contain
exactly the distinct entry ids reported by pack receipt, including
duplicates of held objects and excluding its reported external bases
unless also represented by an entry, with the receipt's entry count,
per-entry encoded lengths and result sizes, and total input bytes
consumed reported separately rather than inferred from staged objects.

**REQ-receive-pack-set-source** (invariant): Object-set queries MUST read the
received objects through the quarantine composite reader and retain reported shallow or
promised cuts, refusing to present an incomplete walk as an exact
checked set for a command needing the unavailable content.

**REQ-receive-pack-verdict-result** (behavior): The verdict MUST return accept,
a whole-push refusal, or per-command refusals with client-visible
reasons, with no power to replace old ids, new ids or resolved names.

> The quarantine composite reader is readable only for the duration of the verdict call;
> retaining it does not extend its lifetime. An unsigned commit first
> pushed to an unrestricted branch is still new to a stricter branch
> when that branch moves to it. The host, not repository-wide novelty,
> chooses which histories have already passed that branch's rules.

## Publication, updates and atomicity

**REQ-receive-pack-atomic** (behavior): Atomicity MUST be required when either
the client selects `atomic` on the wire or the server mandates it (via
its atomicity option or pre-commit policy hook), with any command refusal
established before takeover or batch application preventing every
not-yet-executed reference update, recording server-mandated atomicity
distinctly from client-requested `atomic`, and keeping takeover effects
governed by REQ-receive-pack-takeover-atomic rather than an implied
shared transaction.

**REQ-receive-pack-precommit-hook** (behavior, refines REQ-receive-pack-atomic): When
a server-mandated pre-commit policy hook is supplied, serving MUST invoke
it immediately after any host verdict passes and before object publication
with the checked commands, ordered push options, parsed and verified push
certificate (when present), and the quarantine composite object reader,
rejecting the entire push before publication on any built-in command
failure or policy refusal (reporting `verdict rejected` under `push
rejected` for policy refusals and `serving function failed` for unexpected
callback errors) and committing all admitted ordinary and fall-through
commands in one atomic all-or-nothing reference-update batch (partial
application disabled) with exact per-command old-id expectations even when the client
did not request or negotiate `atomic`.

**REQ-receive-pack-atomic-store** (behavior): An atomic push (whether
client-requested or server-mandated) MUST commit its ordinary and
fall-through updates in one atomic all-or-nothing reference-update batch
(partial application disabled, composed with relational repository guards when
supplied), checked whole before any of that batch's reference changes,
with all-or-none updates within each group the reference store states,
and a crash or failure during application retaining the layout's atomic
or per-reference guarantee and actual per-command outcomes.

> Atomic on the wire means all commands accepted or none. Server-mandated
> atomicity enforces the same single-batch all-or-nothing commit
> even for clients that omit `atomic`. Neither upgrades a per-file loose
> reference store beyond its own stated durability guarantee.

**REQ-receive-pack-no-accepted** (behavior): A push with no accepted update
MUST discard its quarantine store rather than publish otherwise unreferenced
received objects, counting an eligible takeover command as accepted
for this publication decision before the takeover executes.

**REQ-receive-pack-publish** (behavior): With accepted updates, serving MUST
publish the checked quarantine store before asking any reference batch,
retaining the store's own link, collision and durability checks
at its switch even though earlier serving checks passed.

**REQ-receive-pack-pack-publisher** (behavior, refines REQ-receive-pack-publish): When
a pack-publication capability is supplied or discovered via capability
unwrapping on the target store and the received pack's entry count
is at least the configured loose unpack-limit threshold (zero publishing every
non-empty pack as a pack), serving MUST stream thin-pack completion
against admitted external bases directly into a verified `.pack` and
`.idx` pair in quarantine and publish that indexed pack through
the pack-publication capability without re-deflating individual objects through
individual object persistence, falling back to individual object persistence when
pack publication is unavailable or the entry count is below the unpack-limit
threshold.

**REQ-receive-pack-expectation** (invariant): Every ordinary reference update
MUST use
the command's old id as its stored-value expectation, or no reference
for a null old id, including deletion when the old object is missing.

**REQ-receive-pack-bound-name** (invariant): A batch MUST act on exactly the
resolved name approved by the verdict without following it again,
so a destination that has become symbolic fails its id expectation
rather than redirecting the approved change.

**REQ-receive-pack-batches** (behavior): Non-atomic serving MUST apply each
eligible coalesced group in a separate repository batch, recording
its outcome before proceeding to the next group in first-command
order, without retrying a failed expectation as a new approved push.

**REQ-receive-pack-history** (behavior): Successful updates MUST carry the
host's history identity and time through repository history policy,
with the like-git message `push`, writing only the shared update's
history once for coalesced commands and with that update under the
layout's history guarantee, not as a separate whole-push transaction.

**REQ-receive-pack-before-change** (invariant): Whole-push rejection by built-in
checks or verdict MUST take effect before any mutation to repository
objects, references and shallow boundary, discarding
its private quarantine store and leaving no published objects, reference
changes or shallow-boundary changes.

**REQ-receive-pack-guarantee** (invariant): After approval, the push MUST apply
publication and reference updates in ordered phases, each
publish retaining its object-store promotion (pack publication or
individual object persistence) and shallow-boundary store update guarantee and each
batch its reference-store guarantee, with no implied cross-part
transaction even for an atomic reference push.

**REQ-receive-pack-after-publish** (behavior): Failure after successful publish
MUST retain the published objects and report each applied, failed,
not-applied or unknown reference outcome, leaving unreachable
objects to explicit collection rather than attempting unsafe rollback.

**REQ-receive-pack-unknown** (invariant): An uncertain publication or reference
durability outcome MUST remain outcome unknown, never reported as
an unchanged repository or as a successful command on the wire.

## Certificates and nonces

**REQ-receive-pack-nonce-input** (structural): Certificate serving MUST take
the host secret, stable repository identity, clock or current time and finite
nonnegative permitted slop as values, with the issued nonce supplied
explicitly when continuing a continuous conversation.

**REQ-receive-pack-nonce-issue** (wire): An advertised `push-cert=<nonce>`
challenge MUST satisfy REQ-protocol-certificate-nonce-wire and emit
`<decimal-seconds>-<lowercase-hex-mac>` via the configured nonce codec,
defaulting to standard RFC 2104 HMAC in the repository's storage hash format
(HMAC-SHA-1 or HMAC-SHA-256) keyed by the host secret over
`<identity>:<timestamp>`, while providing an opt-in compatibility codec
keyed by `<identity>:<timestamp>` over the host secret seed for mixed-fleet
stateless HTTP receive-pack deployments.

**REQ-receive-pack-nonce-check** (behavior): Stateless HMAC timestamp-nonce
checking MUST report `OK` for the exact issued challenge on a continuous
conversation; `BAD` for malformed `<timestamp>-<hex>` syntax (requiring a
positive decimal timestamp without leading zeros), failed HMAC
verification, or a different challenge on a continuous conversation;
`MISSING` when the certificate carries no `nonce` header; `UNSOLICITED`
when no `push-cert` challenge was advertised; and, in stateless
round-based mode, `OK` when the HMAC over `<identity>:<cert-timestamp>`
is authentic and `|current-time - cert-timestamp| <= slop` (preserving
the signed clock-skew / age difference `current-time - cert-timestamp`
across forward or backward skew), or `SLOP` when the HMAC is authentic
but outside the permitted slop window.

**REQ-receive-pack-nonce-compare** (invariant): Comparisons of an issued or
recomputed nonce with a received nonce MUST take time independent of
matching content for equal-length inputs, including the exact-issued
challenge path, without an early-exit string comparison.

**REQ-receive-pack-nonce-data** (behavior): The verdict MUST receive the issued
and received nonce, stable repository identity, current and issued
times, signed age difference and status, preserving this evidence
even when an authentic nonce is accepted within slop.

**REQ-receive-pack-cert-split** (behavior): A received `certificate version 0.1`
envelope MUST parse `pusher`, optional `pushee`, `nonce`, ordered
`push-option` headers, and `<old-oid> <new-oid> <refname>` command lines,
split the signed payload bytes (through the final command LF) from the
detached signature armor without normalising signed bytes, and delegate
cryptographic verification to the open, algorithm-agnostic
[signature verifier](../object/signatures.md) seam (supporting OpenPGP,
`SSHSIG` including OpenSSH user certificates, X.509, or custom verifiers
rather than hardcoded OpenPGP), with signer trust decided by the
host-supplied verifier, verdict, and pre-commit policy hook.

**REQ-receive-pack-cert-association** (behavior, refines
REQ-protocol-certificate-exclusivity): Unsigned commands accompanying a
push certificate, certified `push-option` headers without negotiated
`push-options`, or outer wire `push-options` failing to match the signed
certificate `push-option` header lines byte-for-byte in exact count and
order MUST fail with protocol error carrying certificate mismatch before
admitting commands, invoking any verdict or hook, or publishing objects.

**REQ-receive-pack-nonce-policy** (behavior): A nonce acceptance rule rejecting
the reported status MUST produce nonce bad as a whole-push verdict
refusal before publication, rather than silently accepting or replacing
the challenge.

**REQ-receive-pack-cert-replay** (structural): The verdict MUST receive the
complete certificate bytes and verification result for host-managed
replay detection, without treating freshness or a valid signature as
proof that the certificate has not previously been accepted.

> A client sends a certificate only after a challenge advertisement.
> Missing or unsolicited nonce evidence can therefore be diagnostic
> data for an envelope already refused by protocol grammar; it does
> not grant a path around that grammar. A fresh certificate can be
> replayed after deletion of its created reference. The host owns
> durable replay records and their coordination with reference updates.

## Ready-made verdicts and hooks

**REQ-receive-pack-deny-delete** (behavior): The supplied deny-deletions verdict
MUST refuse deletion of a branch under refs/heads/ when enabled,
without confusing a creation or unchanged command with deletion.

**REQ-receive-pack-deny-nonff** (behavior): The deny-non-fast-forwards verdict
MUST refuse a non-creation, non-deletion branch update unless its old
commit is an ancestor of its new commit under the supplied graph.

**REQ-receive-pack-object-checker** (behavior, refines REQ-object-builder-raw-check): The
supplied object-checker verdict MUST compose the
[raw object check](../object/builders.md) over received raw objects,
preserving its fsck ids and default severities while applying
the supplied receive.fsck overrides and skip set without weakening
the preceding mandatory link and type checks, with any rejection
rejecting the whole push rather than only a command reaching the
rejected object.

**REQ-receive-pack-metadata-checker** (behavior): The supplied object-checker
verdict MUST compose the contextual metadata check in
[builders](../object/builders.md) over every tree in the physically
arrived set under REQ-receive-pack-arrived, including trees no command reaches
and received copies already held, resolving their identified metadata
through the quarantine composite reader and underlying store with the supplied promised
set, applying REQ-receive-pack-object-checker's receive.fsck policy and skip set
and rejecting the whole push on a refusing finding.

**REQ-receive-pack-metadata-completeness** (invariant): A checker invocation
MUST retain nonpromised unavailable metadata as Missing findings or
source errors and promised absence as unexamined without metadata
refusal, never infer that identified
metadata passed because its blob was not physically received, without
weakening mandatory link checks or fetching an absent target.

**REQ-receive-pack-metadata-omission** (behavior): The checker MUST take an
explicit nonnegative large-blob byte threshold, with compatibility translation supplying `core.bigFileThreshold` or default 536870912,
and produce the appropriate Large finding under REQ-integrity-context-checks
for arrived metadata blobs whose reconstructed size exceeds that
threshold, carrying id, size and threshold instead of their content,
with equality admitting content and deferred metadata read from the
underlying store retaining full-content checks.

> Git's gitmodulesLarge depends on arrival order: index-pack passes no
> content only when the naming tree was processed before the blob, and
> otherwise reads and parses the blob in full, so a push with an
> oversized `.gitmodules` may pass natively where it is refused here, a
> listed divergence in favour of the size bound.

> This composes the same contextual checker used for a repository's
> selected reachable objects, but selects arrived trees as native
> index-pack does, not historical trees in a command's new-object set.
> Creating a branch with an empty baseline and no received trees adds
> no metadata checks. Identified blobs can be held rather than arrived;
> a held tree alone does not bring its historical metadata into scope.
> Command new-object queries remain available to host verdicts without
> expanding the ready-made checker's scope. The promised metadata
> exemption does not excuse a missing link under REQ-receive-pack-links.

**REQ-receive-pack-worktree-verdict** (behavior): Checked-out-branch policy MUST
use the repository's worktree registry and resolved destination,
supporting refuse, warn and ignore separately for updates and
deletions, with warn emitting a notice and warn or ignore supplying
the explicit repository-batch override needed to allow the change.

**REQ-receive-pack-worktree-default** (behavior): Like-git serving MUST default
to refusing updates and deletions of checked-out branches, preserving
the repository batch's final protection check unless overridden.

**REQ-receive-pack-hooks** (behavior): Like-git hook composition MUST run
pre-receive once for a nonempty push over its coalesced command list,
then update for each eligible ordinary resolved update before
publication, with fall-through update hooks following takeover,
post-receive over applied coalesced updates after updates, and
post-update with their names as arguments, with no post-hook when
no update was applied.

**REQ-receive-pack-hook-input** (wire): Hook inputs MUST use Git's old-id,
new-id and reference lines on pre-receive and post-receive stdin,
reference, old-id and new-id arguments for update, and no stdin data
for post-update, using each coalesced update's resolved name once in
all hooks while reports retain every original alias name.

**REQ-receive-pack-hook-permission** (behavior): Every external program hook MUST obtain
host program permission (`host`) before execution, failing as program
refused when withheld, without requiring permission for caller-supplied
in-process verdict, pre-commit policy, or notification functions.

**REQ-receive-pack-hook-quarantine** (behavior): A pre-publication program hook
MUST see a Git-readable directory representation of the quarantine store over
the repository through the Git quarantine environment, or be refused
as push hook refused before publication when the host supplies no
such representation.

**REQ-receive-pack-directory-quarantine** (structural): Like-git composition for a
[directory store](../object/directory.md#marks-publication-ages-and-retention)
MUST materialise the staged objects readable through the quarantine store into
a private Git-readable pack and index in an object directory with
the Git quarantine environment for pre-publication hooks.

**REQ-receive-pack-post-hook-objects** (behavior): Post-receive and post-update
MUST receive object-directory access to the published pushed objects
and, when present, the private certificate blob, retaining that
auxiliary view through post-hook completion without publishing the
certificate.

**REQ-receive-pack-hook-certificate** (wire): Hooks receiving a certificate
MUST receive GIT_PUSH_CERT naming its exact bytes as a blob readable
in their supplied object-directory view, plus Git's signer, key and
verification-status environment fields, without publishing that
auxiliary blob into the repository implicitly.

**REQ-receive-pack-hook-nonce** (wire): Certificate hook environments MUST set
GIT_PUSH_CERT_NONCE and GIT_PUSH_CERT_NONCE_STATUS only when a
challenge was issued, set GIT_PUSH_CERT_NONCE_SLOP only for SLOP, and
omit all three when no certificate is present, using the received
nonce as the hook's challenge value when accepted within slop while
preserving both original values in the push record.

**REQ-receive-pack-hook-options** (wire): Pre-receive and post-receive MUST
receive GIT_PUSH_OPTION_COUNT and numbered GIT_PUSH_OPTION_n values
when push-options was negotiated, including count zero, and none of
those variables when it was not negotiated.

**REQ-receive-pack-hook-failure** (behavior): Pre-receive failure MUST reject
the whole push and update failure its coalesced command group as
push hook refused, with atomicity propagating rejection to all groups.

**REQ-receive-pack-notify** (behavior): After attempted reference updates, the
notification function MUST receive the actual outcomes once, with
its errors and post-hook failures recorded as notification data
without changing a command's already established outcome.

**REQ-receive-pack-hook-output** (behavior): Hook output MUST become bounded
program-message events and, when selected by the host, band-2
messages, never protocol command input or implicit standard output.

**REQ-receive-pack-like-git** (behavior): Like-git assembly MUST translate
`receive.hideRefs` and `transfer.hideRefs` into the served view and name
refusals, `receive.denyDeletes`, `denyNonFastForwards`, `denyCurrentBranch`,
`denyDeleteCurrent`, `fsckObjects`, `receive.fsck.*`, `maxInputSize`,
`advertiseAtomic`, `advertisePushOptions`, `certNonceSeed`, `certNonceSlop`,
`shallowUpdate`, `keepAlive` and `procReceiveRefs` into pure typed options,
takeover selection and composed verdicts for receive-pack serving,
using `transfer.fsckObjects` when `receive.fsckObjects` is unset,
anything-in-store as id policy, and advertising atomic by default
on the files layout as well as on atomic-group layouts.

**REQ-receive-pack-like-git-identity** (behavior): Like-git nonce assembly MUST
select the compatibility nonce codec with the verbatim repository directory
argument bytes supplied to the `receive-pack` service (before path
canonicalization) as its repository identity, so native and library instances
sharing a secret accept each other's challenges under the same time and slop
rules.

**REQ-receive-pack-like-git-size** (behavior): In compatibility translation, native `maxInputSize` zero MUST
translate to no additional configuration cap rather than a zero-byte
receipt, retaining the explicit host bound; `unpackLimit` selects
storage representation only and never changes checks or visibility.

**REQ-receive-pack-like-git-unpack-limit** (behavior): Like-git composition for
a directory store MUST translate `receive.unpackLimit`, otherwise
`transfer.unpackLimit`, otherwise 100 into a plain-integer unpack-limit
option telling serving that a received pack with fewer entries than
that threshold publishes loose objects through individual object persistence and one
with at least that many entries publishes directly as an indexed pack
through the pack-publication capability, changing storage representation only and never
changing validation, visibility or outcome.

**REQ-receive-pack-like-git-http-identity** (behavior): Like-git serving behind
the HTTP adapter MUST take its history identity, when the request
environment carries neither `GIT_COMMITTER_NAME` nor `GIT_COMMITTER_EMAIL`,
as the name `REMOTE_USER`, or `anonymous` when absent or empty, and the
email that name followed by `@http.` and `REMOTE_ADDR`, or `(none)` when
absent or empty, as git http-backend sets them, keeping explicit
identity variables when present.

**REQ-receive-pack-namespace** (behavior, refines REQ-upload-pack-namespace): Namespaced
push serving (compatibility translation of `GIT_NAMESPACE`) MUST advertise only the namespace's references under
their stripped names, resolve, check and update each command under its
prefixed name, apply checked-out-branch policy to the prefixed
destination, give hooks and reports the client's stripped names, and
advertise no reference outside the namespace.

> When pack publication is supplied with an unpack-limit threshold of zero
> (the plain uninitialized option), every non-empty received pack completes thin bases
> in quarantine and publishes directly as `.pack` + `.idx` without
> re-deflating individual objects; `config/*` compatibility translation
> supplies Git's 100-entry default threshold unless configured otherwise.
> Git advertises references outside `GIT_NAMESPACE` as `.have` ids and
> compares the client's unprefixed name with worktree HEADs when applying
> `denyCurrentBranch`; here no out-of-namespace id is advertised and the
> prefixed destination is the one compared, both listed differences.

> updateInstead is a porcelain composition with checkout and its
> worktree guarantees, not an override meaning ignore. Selecting it
> without that composition fails as invalid serving policy. The verdict
> accepts or rejects; takeover is a separate function after publication.
>
> The directory composition materialises a private hook-readable view
> without assuming any particular representation of quarantine staging.
> A host with other storage can supply a materialised directory adapter
> or use in-process functions. The adapter and auxiliary certificate
> blob are private, retained through post-hooks and removed before
> return.

## Reports and endings

### Taking over selected commands

**REQ-receive-pack-takeover-select** (behavior): Like-git selection MUST match
`receive.procReceiveRefs` entries as literal prefixes with trailing
slashes removed, matching the whole name or a prefix ending before
slash, without glob expansion, against each raw received command name
before pre-receive, symbolic resolution and alias coalescing, retaining
that selection on the original command; a coalesced group selected by
any member is handed over once with every member's selection as data.

**REQ-receive-pack-takeover-modifiers** (behavior): A selection entry MUST admit
all creation, deletion and modification actions when it has no colon;
otherwise characters before its first colon select a for null old,
d for null new, m for both nonnull, and ! for inverse prefix matching,
ignoring other modifier characters as Git does, with no action letters
selecting no actions and entries combined by logical OR rather than
ordered exclusions.

**REQ-receive-pack-takeover-call** (behavior): After built-in checks, verdict
and successful object publication, serving MUST invoke the takeover
once with all selected eligible coalesced commands, their original
and resolved names, checked object source, push options, certificate
evidence, atomic flag and cancellation, without passing refused groups
as executable commands or retaining a reference transaction lock
across the call.

**REQ-receive-pack-takeover-ownership** (invariant): Serving MUST apply only
unselected and fall-through commands itself, leaving the takeover
responsible for its reported effects and their durability, requiring
in-process reference changes to use repository batches and treating
program-hook writes under native-directory interoperation rules.

**REQ-receive-pack-takeover-result** (behavior): The takeover MUST return one
terminal result per selected command, success with zero or more actual
destination reports, rejection with reason, or fall-through; actual
reports carry optional reference, old id, new id and forced-update,
with multiple successful reports preserving one-to-many outcomes.

**REQ-receive-pack-takeover-fall** (behavior): Fall-through MUST run the
ordinary updater on the original approved resolved command with its
unchanged old and new ids, repository checks and update hook, without
using reported refname or oid options as a request to rewrite it.

**REQ-receive-pack-takeover-checks** (invariant): Takeover MUST NOT override a
built-in refusal, revive a verdict-rejected command, waive object
integrity, or silently expand the names and values approved for an
ordinary update; its own destinations remain the host's responsibility.

**REQ-receive-pack-takeover-atomic** (behavior): An atomic takeover push MUST
convey atomic to the function or hook, stop unexecuted ordinary work
when takeover rejects or fails, and retain completed takeover effects
if its other commands or the ordinary batch fail, with no implied
all-or-none transaction across these independently owned halves.

**REQ-receive-pack-takeover-failure** (behavior): Missing, unknown, conflicting
or malformed results, failed negotiation, nonzero hook exit or a
failed function MUST retain serving function failed or push hook
refused as the cause, mark unreported potentially executed commands
unknown, and preserve reported and independently established effects
without retrying the function or hook.

**REQ-receive-pack-proc-permission** (behavior): Like-git takeover MUST run the
configured proc-receive hook under REQ-receive-pack-hook-permission with access
to published objects, bounded stderr as program-message events and
stdout reserved for its protocol, failing a missing hook as push
hook refused for selected commands, with unselected eligible commands
still applied in a non-atomic push and atomicity instead preventing
every unexecuted ordinary update on hook failure or rejection.

**REQ-receive-pack-proc-version** (wire): The hook handshake MUST send one
pkt-line `version=1[NUL features] LF` and flush, features atomic when
required followed by push-options when negotiated, separated by SP,
then require the hook's version=1 reply and flush, accepting its
push-options selection only when offered and rejecting unknown
selected versions or features as push hook refused.

**REQ-receive-pack-proc-commands** (wire): After the handshake, serving MUST
send each selected command as one pkt-line `old SP new SP ref`
without LF, in command order, then flush, followed by one packet of
exact bytes per push option and flush only when the hook selected
push-options, including an empty option list's flush.

**REQ-receive-pack-proc-replies** (wire): Hook replies MUST be pkt-lines
`ok SP ref` or `ng SP ref[SP reason]`, optional terminal LF accepted,
with missing ng reason meaning failed, optional records after ok
of `option SP refname SP ref`, `option SP old-oid SP oid`,
`option SP new-oid SP oid`, `option SP forced-update` and
`option SP fall-through`, and a final flush, each option bound to
its preceding ok and ids in the repository's storage format, ignoring
unknown option keys without rejecting the hook exchange.

**REQ-receive-pack-proc-report** (wire): Report-status-v2 MUST emit each taken
command's ok or ng under its original name and its actual-destination
option records under REQ-protocol-report-v2, repeating ok for multiple
actual outcomes, omitting fall-through from the client report and
reporting ordinary results for those commands while retaining any
preceding refname, oid and forced-update report metadata even when
fall-through follows it; report-status emits only the original-name
status, without destination options.

**REQ-receive-pack-takeover-record** (behavior): The push record MUST distinguish
selection, takeover reports, known effects, unknown effects,
fall-through and ordinary batch outcomes, and notifications receive
those actual outcomes without inventing an update to a pseudo-reference
merely because the hook accepted it.

> A negative selector is an inverse match for its action class, not a
> veto over other selectors. `!a:refs/heads/private` selects creations
> elsewhere; `!:refs/heads/private` has no action letters and selects
> nothing. Prefix refs/for matches refs/for/x, not refs/format.
>
> Git publishes objects before proc-receive and never applies taken
> commands itself. Atomic is conveyed to the hook, not a two-phase
> commit with it. A hook can install refs/heads/taken, reject a second
> command, and leave taken installed while ordinary work is refused.
> Hosts needing one transaction coordinate their own takeover effects;
> the ordinary files or reftable batch cannot roll back a hook.

### Reporting

**REQ-receive-pack-report** (wire): Serving MUST emit the selected report-status
or report-status-v2 form with actual unpack and per-command outcomes,
reporting a coalesced update under every original command name and
using v2 option lines only for actual reported destination or value
metadata, including actual takeover results.

**REQ-receive-pack-report-atomic** (wire): An atomic push with a refusal
established before any takeover or batch application MUST report ng
for every command,
retaining each refused command's reason and marking the others as
atomic push failure; a failure during per-reference application instead
reports actual per-command outcomes, with ok only for applied commands
and ng carrying failure, non-application or uncertainty for the others,
and every coalesced alias reporting its shared update's outcome.

**REQ-receive-pack-report-redaction** (behavior): Reports MUST expose policy
reasons but replace internal storage details and hidden-existence
information with generic failure text, preserving full causes only
in the caller's record.

**REQ-receive-pack-record** (behavior): Every ending MUST return a push record
with all parsed commands' outcomes, received counts and sizes,
verdict and certificate evidence, object-publication state, boundary
and mapping changes, reference and history changes, notifications
and whether the client report completed, retaining membership dispositions
and aggregate proof work separately from name-policy and verdict decisions.

**REQ-receive-pack-success** (behavior): A successful push MUST have applied
every accepted command with its required durability and completed
any negotiated report, with a flush-only empty push completing under
the empty-push rule instead.

**REQ-receive-pack-rejection-result** (behavior): A push completing receipt,
checks, any eligible updates and reporting with command refusals MUST
return push rejected with its per-command causes, even when other
non-atomic commands were applied, unless a whole-request protocol,
integrity, cancellation or dependency failure determines its ending.

**REQ-receive-pack-outcomes** (behavior): A call that ends MUST end in success,
push rejected, protocol error, membership unavailable, invalid serving policy, serving
function failed, format mismatch, invalid configuration, program
refused, cancelled, carrier failure, or a kind from required source,
pack receipt, object-store, shallow-store, signature, exact walk,
reference or repository batch operations, each for a present cause,
with name refused, outside view, verdict rejected, push hook refused
and nonce bad retained as specific command or whole-push causes.

**REQ-receive-pack-error-data** (behavior): Failures MUST preserve their distinct
kinds, phase, affected command and resolved name, relevant object or
link, expected and observed values, bound, underlying failure and
complete push record, without relying on message-text parsing.

**REQ-receive-pack-precedence** (behavior): Locally detectable format mismatch
MUST precede invalid serving policy, which precedes already raised
cancellation, all before conversation use, receipt or host callbacks
and independent of command names or the layout's atomic grouping;
parsed certificate mismatch and whole-request integrity failures
precede the host verdict and all publication.

**REQ-receive-pack-live** (behavior): Serving MUST succeed when inputs and peer
bytes are valid, every check and policy accepts, expectations hold,
receipt, publication and batches meet their success conditions, the
conversation completes and cancellation remains unraised.

**REQ-receive-pack-terminal** (invariant): A report-delivery failure MUST NOT
undo an applied update, rerun a verdict, replay the push or erase
known publication and reference outcomes from the caller's record.

**REQ-receive-pack-release** (behavior): Every ending MUST discard any still
open private quarantine store and release owned streams, hooks and temporary
hook storage, retaining cleanup failure and any already applied
changes in the result, with no activity continuing after return.

## Conformance

**REQ-receive-pack-native** (wire): With equivalent policies and sound inputs,
serving MUST interoperate with native Git push and receive-pack in
both hash formats and conversation kinds, matching status meanings
and ordinary refusal wording except for the explicit differences
here and the governing object and reference contracts.

> Oracle cases include non-fast-forward denial; checked-out branch
> refuse, warn and ignore; push options; one bad target in an atomic
> and non-atomic push; certificates; and equal or conflicting aliases.
> A report-status-v2 ordinary push needs no option lines; those lines
> describe additional actual outcomes, not unconditional decoration.
> Takeover oracles include a scripted proc-receive hook reporting a
> renamed destination, fall-through, push options and a mixed atomic
> push where a hook-owned update survives another command's failure.
> Git can report that taken command ng after a later ordinary atomic
> failure even though the hook changed its destination. Here the record
> and reports retain known takeover success rather than claim rollback.
> Hook version 1 and a terminal flush are required here; Git accepts
> some missing-version or EOF-terminated replies. Built-in checks and
> the host verdict still precede every takeover, unlike bypasses in
> native proc-receive. Coalescing keeps its existing alias divergence.
>
> Deliberate differences from native Git: at either view-restricted
> level, an unsent hidden blob linked by a pushed tree is refused,
> where Git makes it public. Like-git selects anything-in-store and
> permits that link, explicitly foregoing view isolation. Any pushed
> object's broken links reject the whole push, where Git can apply
> the good command and retain the bad commit. Coalesced names report
> one actual outcome, where Git can report an alias ok after its target
> hook refused. Checks, verdicts and hooks use coalesced resolved names,
> rather than preserving original alias rows in hook input, and batches
> never follow a destination retargeted after approval. Deletions keep
> the old-id expectation even if the old object is missing.
>
> Commands beside a certificate are refused, where Git accepts both
> signed and unsigned commands; differing certified options are
> refused by both. Nonce freshness alone prevents no replay in either.
> Both nonce comparison paths take content-independent time here;
> Git's exact-issued shortcut uses an early-exit string comparison.
> Update hooks run before object publication here, as part of the
> one verdict; native Git runs them after migration. Notification runs
> before the final report here; Git emits the report before post-hooks.
> Auxiliary certificate bytes are not implicitly persisted. Quarantine
> visibility, receipt bounds, checked-out protection, branch typing
> and reference durability retain their stronger lower-level contracts.
