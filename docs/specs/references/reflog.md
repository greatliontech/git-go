# Reference history (reflog)

This document defines the optional Git reflog capability (`reference/reflog`)
over [references](store.md): history entries, history properties and retention
modes (including no retention), co-committed batch logging, orthogonal
attachment of a separate reflog backend to any pure reference store, reading,
existence probing, history listing, reachability root collection, history
append, selected-entry and selected-set deletion/expiry, reference-and-history
transfer, and store-to-store history migration. The physical file and table
realizations are specified in [files](files.md) and [reftable](reftable.md).

A pure reference store (such as a history-free in-memory store or a SQL store
recording custom non-Git audit rows in its own schema) need not implement
`reference/reflog`; when a caller invokes a logged batch update with history
inputs or requests history-preserving migration against a store that does not
support the required `reference/reflog` capability, the operation fails before
any mutation with capability unavailable.

## Terminology

**history entry** (term): a record of one change to one
reference: the object id it resolved to before and after, or that it resolved to
none, who made the change as a name and an address, when as whole seconds from 1
to 2^63 - 1 and a zone offset in whole minutes within 5999 either way, and why
as a message; none of the name, the address and the message contains a newline
or a zero byte, the name and address contain no `<` or `>`, and the three
together are within the size the store states it records.

**invalid history entry** (term): the error kind
whose cause is that an update or history operation carries who, when or why
outside what a history entry can hold.

**history selection changed** (term): the error kind
caused by a history operation's expected
ordered entries or existence differing from the locked history, including a
selected ordinal no longer identifying the supplied entry.

**invalid history operation** (term): the error kind
caused by a negative or out-of-range history
ordinal, a transfer of a symbolic reference, equal transfer names, or
incompatible history options.

**history operation** (term): explicit expiry, rename or copy with a reference,
selected-entry deletion, whole-history removal or history append, each naming
the histories and entries it changes.

**history append** (term): the history operation
that appends one entry, with the ids, identity, moment and message it is given,
to a reference's history without reading or changing the reference's value,
whether or not the reference exists.

## Batch history and co-commit

**REQ-reference-batch-history** (behavior): An update in a logged reference
batch that carries who, when and why MUST, when the batch succeeds, have a
history entry written as part of the batch for the reference it applied to and,
only when the batch or store's history properties select a tracked symbolic
reference (such as `HEAD` in Git compatibility) that survives the batch and the
update applied to that symbolic reference's pre-batch resolved target (existing
or unborn) or was made through that symbolic reference, for that tracked
symbolic reference as well, using the supplied symbolic-reference log message
when present or the update's message otherwise.

**REQ-reference-batch-entries** (invariant): An update's history entries MUST become
readable no earlier than the update's change, be present when the batch succeeds
unless the update deleted the reference and the store states that history does
not survive deletion, and be absent, once the batch has ended, for an update it
left unapplied.

> Git's rebase ends with two messages, "rebase (finish): returning to
> refs/heads/x" on `HEAD` and "rebase (finish): refs/heads/x onto …" on
> the branch; an update may carry both. A store that has changed a reference and
> then cannot write its history entry puts the old value back under the lock it
> still holds, so that the batch fails having changed nothing.

## History

**REQ-reference-history-read** (behavior): Reading a reference's history
MUST yield its entries as a stream, newest first, and
an empty stream for a name with no readable entries, returning retained history
even when its reference no longer exists if the layout retains that history.

**REQ-reference-history-entry** (invariant): A history entry MUST
record the object id the reference resolved to before and after the change, or
that it resolved to none, the identity that made the change, the moment, and a
message, except for the old-id relinking explicitly selected by a history
rewrite and layout-defined transfer entries.

**REQ-reference-history-with-batch** (invariant): A history entry MUST be written with
the batch it records, appended by a history append naming its reference, or
moved, copied, rewritten or removed by a history operation naming it, including
that operation's specified destination and any configured tracked-symref or
transfer retarget-symref entries and tip update without another log append.

**REQ-reference-history-expire** (behavior): Explicit history expiry
MUST use selected-set deletion with the predicate that an entry's moment is
earlier than the supplied cutoff, never as implicit maintenance.

**REQ-reference-history-roots** (invariant): The object ids in a reference's history
entries MUST be roots, as the removal specification
defines them, for as long as the entries exist.

**REQ-reference-history-exists** (behavior): A history-existence query
MUST return whether the layout holds a log for the
named reference at one moment during the read, independently of its entry count,
without creating history or waiting for writer exclusion.

**REQ-reference-history-inputs** (structural): A changing history operation MUST take
its view, names, reference expectations, observed ordered history and existence
expectations except for predicate selection, selected ordinal, ordinal set or
entry predicate where applicable, rewrite and tip-update choices, transfer
identity, time, verbatim message, optional symref-retargeting and symref-log
selection, finite lock-wait bounds and cancellation.

**REQ-reference-history-check** (behavior): A history operation MUST check its inputs,
reference expectations and any required complete history expectations under
writer exclusion before changing anything, refusing a history-expectation
mismatch as history selection changed and an invalid selection as invalid
history operation, with predicate selection taking no history expectation and
evaluating the then-current locked history, and invalid name then already-raised
cancellation taking precedence over these checks.

**REQ-reference-history-transfer** (behavior): Reference-and-history rename or
copy MUST install the source direct value and
history at the destination, with replacement authorized by its checked
expectation, applying the layout's rule for retaining or replacing prior
destination history, with rename removing the source reference and history and
copy retaining both, then recording the layout's transfer entries when source
history exists or explicit log recording is selected.

**REQ-reference-history-transfer-entry** (wire): A history transfer MUST record the
caller-supplied message verbatim (including an empty string) with explicit
caller identity and time on transfer entries when transfer entries are written,
including any configured retargeted-symref tip-to-absent and absent-to-tip
entries on rename, while preserving every inherited entry's identity, time and
message.

**REQ-reference-history-delete-entry** (behavior): Selected-entry deletion
MUST remove exactly ordinal n in the checked
newest-first history, zero denoting newest, preserving retained order and all
entry fields except the old ids changed by an explicitly selected rewrite.

**REQ-reference-history-delete-set** (behavior): Selected-set deletion MUST remove
exactly the entries identified by a supplied finite set of newest-first ordinals
or by a predicate evaluated once per original entry under the history's writer
exclusion after expectation checks, fixing the entire selection before
rewriting, with all ordinals relative to the same observed history required as
their expectation, the predicate taking no history expectation, and an invalid
ordinal refusing the operation before any deletion.

**REQ-reference-history-set-publication** (invariant): Selected-set deletion MUST
publish a nonempty selection's edit once per affected layout unit, retaining
order and fields except selected REQ-reference-history-rewrite relinking across the
complete retained sequence, with tip update and delete-if-empty governed by
REQ-reference-history-update-tip and the same reference expectations, exclusion and
guarantees as single-entry deletion, with history expectations governed by
REQ-reference-history-check.

**REQ-reference-history-empty-selection** (behavior): An empty ordinal set or
predicate matching no entry MUST return an unchanged selection result after its
required checks, without publication, rewrite, tip update or delete-if-empty
effects for that selection, preserving log existence exactly, including an
absent log, a zero-length files log or a reftable existence marker.

> The predicate is the caller's policy. Native reachable/unreachable
> cutoffs, gc.<pattern> lookup, HEAD reachability preparation,
> unconditional unreachable classification (when a non-HEAD reference
> does not peel to a commit or the unreachable cutoff is no later than
> the general cutoff) and stale-fix belong to maintenance composition,
> not the store. A predicate sees original entries, not rewritten old ids.
> Files-native expiry with --rewrite can instead pass a relinked old
> id to its pruning callback. Explicit selection here avoids making
> policy depend on the physical rewrite order.
>
> Divergence: native `reflog delete A@{0} A@{2}` publishes twice,
> shifting the second ordinal; from c0 through c4 it removes c4 and c1.
> The set form removes c4 and c2. Like-git translation resolves ordinals
> against history observed before the call and supplies that
> expectation; it does not emulate native's sequential shifting.
> Predicate expiry serializes on the lock without a history expectation.
> Native no-match expiry rewrites a files log or writes a reftable;
> this operation leaves both bytes and log existence unchanged.
> Native expiry of an absent log fails; empty predicate selection here
> succeeds without creating a log. Files transfer-temporary cleanup
> remains a separate preceding effect with its own update summary.

**REQ-reference-history-rewrite** (behavior): Retained-history rewrite
MUST relink each retained entry's old id to the preceding retained entry's new
id in oldest-first order, with the oldest entry's old id following the layout's
native rule when no predecessor remains.

**REQ-reference-history-update-tip** (behavior): Selected tip update MUST set a direct
reference to the newest retained entry's non-absent new id without appending
history, leaving symbolic references, a reference whose newest retained new id
is absent, and a reference with no retained entry unchanged, except that
delete-if-empty removes reference and log when explicitly selected and no entry
remains.

**REQ-reference-history-remove** (behavior): Whole-history removal MUST remove the log
and every retained entry, succeeding unchanged when absent, with reference
deletion only when explicitly selected and without deleting any object formerly
named by the log.

**REQ-reference-history-append** (behavior): A history append
MUST take a view, a reference name, an old id
and a new id each either the absent id or an id of the repository's hash format,
an identity, a moment and a message, and write one history entry holding exactly
those fields at the newest position of the named reference's history, creating
the history where the layout keeps none, under the layout's writer exclusion for
that reference.

**REQ-reference-history-append-message** (wire): The message a history append records
MUST be the supplied message with each maximal
run of ASCII whitespace bytes replaced by one space and leading and trailing
whitespace removed, an empty result recorded as the empty message.

**REQ-reference-history-list** (behavior): A history listing
MUST yield, as a stream in reference name order,
the name of every reference of the view for which the layout holds a history,
whether or not the reference exists and whether or not the history has entries.

> `reflog write <ref> <old> <new> <message>` is the append: git
> requires a root name or a valid name, and that each non-absent id
> names a held object; the repository composition makes that check,
> as it does for a batch's targets, while the store checks the ids'
> format. Git normalizes the message as REQ-reference-history-append-message
> says (for example, `line one\nline two  ` is recorded as
> `line one line two`); an update's entry is instead refused as an
> invalid history entry when it carries a newline. `reflog list` is
> the listing; the appended entry's ids are roots under
> REQ-reference-history-roots, and the log of a reference that does not
> exist is created by the append.

**REQ-reference-history-serialization** (invariant): History operations MUST serialize
with batches and other history operations through the layout's whole-operation
exclusion and native writer locks, retaining the supplied maintenance lock hold
through durable root withdrawal.

**REQ-reference-history-guarantee** (invariant, refines REQ-operations-guarantee-named):
Changing history operations MUST give atomic within one layout publication unit
and execute per-unit across units, naming reference and history effects
separately and reporting every completed, failed and unattempted step, with no
whole-files-rename transaction inferred from an atomic log-file rename.

**REQ-reference-history-durable** (invariant): Successful history changes MUST outlast
a crash, with uncertain publication durability reported as outcome unknown and
cancellation following the active step's guarantee.

**REQ-reference-history-result** (behavior): A history result or
error MUST carry source and destination, selected entries and original ordinals,
removed and rewritten entries, old and new reference states, log existence and
completed steps, retaining expected and observed history on mismatch.

**REQ-reference-history-live** (behavior): History operations MUST succeed when names
and options are valid, expectations hold, required records decode, reference
rules pass, locks arrive within their bounds, the supplied maintenance lock hold
remains valid, storage and durability succeed and cancellation remains unraised.

> Deleting every entry differs from removing the log itself: git's
> `reflog exists` still succeeds on an emptied log. Native
> `reflog delete --rewrite --updateref` leaves a reference unchanged
> when no entry remains; stash drop additionally deletes it. Equal
> timestamps do not identify entries. The explicit history expectation
> prevents a concurrent push from retargeting an ordinal deletion.
> History policy decides ordinary entry creation, not whether an
> existing log is transferred, removed or retained after ref deletion.
>
> An entry holds what git's two formats hold: ids, a name and address
> without newlines or angle brackets, whole seconds, a zone in whole
> minutes, a message without newlines. Git's reflog line cannot hold
> more, and a store never truncates; an update carrying more fails as an
> invalid history entry. Whether to record an entry at all is decided
> above the store and told per update; a store that keeps history after
> a reference is deleted says so. `refs/stash` depends on its history:
> an update can require its entry whatever the policy. Git's formats
> record ids only, so an entry records what the reference resolved to,
> not a symbolic name it held.
