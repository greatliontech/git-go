# Reusing recorded resolutions

Rerere identifies a conflict independently of its path and remembers
its resolved content. It composes
[content merging](../merge/content.md),
[worktree transitions](../merge/worktree.md),
[state projection](../merge/state-files.md) and
[index edits](../worktree/index-changes.md) and
[file trees](../worktree/filesystem.md). Its store is an explicit
seam, not an object store. [Operations](../contracts/operations.md)
govern ownership, durability and cancellation. The native baseline is
the pinned Git oracle, including SHA-256 repositories and maintenance inquiry.

## Values

**conflict identity** (term): the repository-hash digest of the
normalized conflicting sides described below, independent of path,
marker labels and surrounding nonconflicting content.

**rerere recording** (term): one conflict identity's numbered variants,
each holding a normalized whole-file preimage, an optional resolved
whole-file postimage and their timestamps; thisimage is the current
normalized whole-file replay input, not another remembered resolution.

**rerere store** (term): storage addressed by conflict identity and
variant, exposing image reads, recording publication, use-time update,
explicit removal and stale-variant inquiry, with memory and native
directory representations of the same recording values.

**rerere resolver** (term): the post-installation whole-file pass that
normalizes the conflicted file as it stands after checkout conversion,
finds its conflict identity and tries recorded resolutions through the
content merge, returning replayed bytes or decline as data.

**rerere recorder** (term): the explicitly selected operation that
captures conflicted preimages, records completed manual resolutions,
tries replay and reports the resulting file, optional index and
tracking-record changes to its enclosing worktree transition.

**malformed rerere data** (term): the error kind caused by invalid
conflict-marker structure, an invalid supplied conflict identity or
variant, or malformed recognized tracking or recording data, carrying
the path, identity, variant and offending field or byte position when
available.

**rerere resolution absent** (term): the error kind caused by forget
finding no recorded resolution that replays for a selected current
conflict, carrying its path and conflict identity when available.

**REQ-rerere-inputs** (structural): Rerere operations MUST take the store,
repository hash format, image or worktree/index inputs, tracking data,
resolved enablement and autoupdate, marker size, attributes, merge
drivers and options, result bound, explicit time and cutoffs, finite
dependency wait bounds and cancellation as applicable explicit values.

**REQ-rerere-explicit** (invariant): Core rerere MUST read no ambient
configuration, discover no repository and start no implicit maintenance.

**REQ-rerere-enable** (behavior): Compatibility enablement MUST use explicit
`rerere.enabled` when set, otherwise whether the common-directory
`rr-cache` is a directory, with false disabling even an existing cache
and true allowing creation on the first changing request.

**REQ-rerere-disabled** (behavior): A disabled rerere operation MUST return an
unchanged or empty result without creating `rr-cache`, `MERGE_RR` or locks,
after input validation and initial cancellation checks, with the store's
maintenance inquiry independent of operation enablement.

**REQ-rerere-config** (behavior): Compatibility translation MUST resolve
`rerere.autoupdate`, default false, with an explicit typed autoupdate
choice taking precedence, retaining the content merge's marker-size
attribute and driver rules.

## Normalization and identity

**REQ-rerere-marker** (wire): Native marker recognition MUST accept a line
starting with exactly marker-size copies of `<`, `|`, `=` or `>`,
followed by space, tab, LF or CR, additionally requiring that following
byte to be space for `<` and `>`, with remaining label bytes ignored
and only a recognized opening `<` starting a conflict scan.

**REQ-rerere-structure** (wire): A recognized opening marker MUST begin
side one, an optional `|` switch from side one to discarded ancestor
content, `=` switch from side one or ancestor to side two, and `>`
close side two, with an out-of-order marker or EOF inside a conflict
reported as malformed rerere data for an explicit identity call and
handled by REQ-rerere-scan-malformed in a recorder scan; outside a conflict,
non-opening markers are ordinary content.

**REQ-rerere-nested** (wire): A nested opening marker MUST be normalized
recursively (discarding its own ancestor section, sorting its two sides
lexicographically, and wrapping them in unlabeled marker-size `<`, `=`
and `>` lines) with no independent hash update and appended to side one
when encountered in the outer side one or to side two when encountered
in the outer ancestor section or side two.

**REQ-rerere-side-order** (wire): Normalization MUST compare the complete
side byte sequences lexicographically as unsigned bytes, shorter first
when one is a prefix, and put the lesser side first without changing
either side's content or whitespace.

**REQ-rerere-preimage** (wire): Normalized preimage and thisimage MUST
retain surrounding lines and replace each conflict with unlabeled
marker-size `<` bytes and LF, sorted side one, marker-size `=` bytes
and LF, sorted side two, marker-size `>` bytes and LF, omitting the
ancestor section and all original marker labels and endings.

**REQ-rerere-hash** (wire): Identity computation MUST hash, in top-level
conflict order, sorted side one followed by one NUL and sorted side
two followed by one NUL, using SHA-1 for a SHA-1 repository and SHA-256
for a SHA-256 repository, without an object header, path, context or
normalized outer markers in the digest input.

**REQ-rerere-no-conflict** (behavior): Scanning bytes with no recognized
opening marker MUST return no conflict rather than create a recording
under the empty-input digest.

**REQ-rerere-context-nul** (wire): Native normalization MUST copy each
nonconflict physical line only through its first NUL, while hashing
and copying conflict-side buffers by their full byte lengths.

> Probe: sides `ours\n` and `theirs\n` hash the bytes
> `ours\n\0theirs\n\0`, giving SHA-1
> `29e0bdfa17c1bdf250537eab0e572c39700dbd54` and SHA-256
> `235411d827a6f03e52a655700937942a55b789a138700c2b498c98a14d443908`.
> Native conflict-identity hashing uses the repository's configured hash
> algorithm (SHA-1 or SHA-256) rather than hardcoding SHA-1. Normalized
> unlabeled `<` and `>` lines are replay data, not recognizable native
> opening/closing marker lines.

## Recording representation

**REQ-rerere-seam** (structural): The store MUST admit caller-supplied
implementations and ready-made memory storage without requiring a
host path, preserving the same image, timestamp and variant semantics.

**REQ-rerere-layout** (wire): Directory recordings MUST occupy
`rr-cache/<hex>/` in the repository's common directory, where hex is
the complete lowercase conflict identity, with `preimage`, `postimage`
and `thisimage` for variant zero and those names followed by `.N` for
positive decimal variant N, without an object-store fanout.

**REQ-rerere-variant-state** (behavior): A variant MUST be considered
replayable exactly when both preimage and postimage exist, with
preimage-only unresolved, postimage-only incomplete and thisimage
alone not reserving a variant or proving a remembered resolution.

**REQ-rerere-variant-select** (behavior): A new recording MUST use the
lowest nonnegative variant with neither preimage nor postimage,
claiming its preimage with REQ-filesystem-create-only under the common-store
lock before assigning it to tracking, retrying selection on entry
exists, and retaining an already assigned outstanding variant only
when REQ-rerere-recapture has not discarded it.

**REQ-rerere-tracking** (wire): Native MERGE_RR projection MUST contain
records in bytewise path order, each a full lowercase conflict hex id,
`.N` only for positive variant N, one tab, the unquoted tree-path bytes
and one NUL, without LF framing, in the selected worktree's repository
directory rather than the common directory.

**REQ-rerere-tracking-read** (behavior): Tracking decoding MUST reject
invalid hash widths or digits, negative or nondecimal variants,
missing tab or NUL, duplicate paths and unsafe tree paths as malformed
rerere data, treating an absent MERGE_RR as empty tracking.

**REQ-rerere-tracking-project** (behavior): MERGE_RR changes MUST use the
file tree's lock file MERGE_RR.lock and publication by rename for
replacement, or durable removal for clear, using REQ-merge-state-native-publish
and recorded native-file images when an owning transition exists and
direct publication otherwise, without inferring an operation kind from
the file's presence.

**REQ-rerere-stopped-tracking** (behavior): Standalone record/replay,
clear or forget at a ready operation stop, including a stash stop
under REQ-merge-state-stash-rerere, MUST record its changed MERGE_RR bytes or
absence as a new native-file transition under operation exclusion,
preserving the stopped frame and its worktree undo images, without
replaying the previous recorder output; an installing or pending
transition instead retains operation not ready before any change.

> After a conflicted stash application, clearing rerere removes `MERGE_RR`
> and the unresolved cache directory including `thisimage`, while leaving
> the working file and unmerged index unchanged. Ready stash state is
> therefore not an operation-busy refusal here; its native projection
> changes through the existing recorded transition contract.

**REQ-rerere-read-consistency** (invariant): A recording read MUST return
one complete published image and its same-instance modification time
under REQ-filesystem-timestamp-read, using publication by rename for image
replacement, never mixing bytes or metadata from different instances
or claiming an atomic multi-image snapshot on a per-file tree.

**REQ-rerere-record-guarantee** (invariant): Recording publication MUST
execute in ordered phases: durably remove any postimage being invalidated,
then publish or create the complete preimage with its timestamp;
resolution recording publishes the complete postimage with its
timestamp as one step, using publication by rename for replacements
and reporting every completed step and any outcome unknown.

**REQ-rerere-no-new-lock** (invariant): Directory composition MUST derive
common-store exclusion from the file tree's lock file at
`rr-cache/<hex>.lock`, held while selecting, reading for change,
claiming, publishing, refreshing or removing that identity's variants,
and image publication from publication by rename, without treating
per-worktree MERGE_RR.lock as common-store exclusion.

**REQ-rerere-lock-order** (invariant): Changing worktree rerere MUST take
operation exclusion before index exclusion when needed, then
MERGE_RR.lock, then at most one common-store identity lock at a time,
borrowing already held exclusions and retaining each identity lock
through its required durability work under REQ-filesystem-lock-done.

**REQ-rerere-image-time** (behavior): Image publication MUST supply the
capture or resolution time as the initial modification time under
REQ-filesystem-timestamp-initial for create-only claims, or set it through
REQ-filesystem-timestamp-set on the complete temporary file before publication
by rename, making the timestamp visible with the complete bytes.

> Divergence: native rerere writes cache images directly in place
> without temporary-file rename publication or common-store per-identity
> lock exclusion, and rewrites the working file directly during replay.
> Whole-image rename publication, create-only claims and the common-store
> lock strengthen library-only interleavings; native processes do not
> take the common-store lock. A directory reports its completed steps.
> Capture here also removes any stray postimage before publishing
> preimage (matching native forget's postimage-first removal, whereas
> native capture writes preimage before unlinking postimage), so a
> replacement preimage is never paired with an invalidated postimage.
>
> Divergence: malformed tracking is refused before path access rather
> than accepted through native `MERGE_RR` loading's lenient
> signed-integer variant parsing or last-entry-wins duplicate-path
> insertion. No malformed tracking bytes grant authority to read or
> write outside the supplied file tree here.

## Replay

**REQ-rerere-replay-order** (behavior): Resolution MUST try replayable
variants in increasing numeric order and select the first clean
three-way result, declining successfully when every attempted result
is conflicted or no replayable variant exists.

**REQ-rerere-replay-merge** (behavior): Each replay MUST merge the stored
preimage as base, thisimage normalized from the installed whole file
as it stands as ours and stored postimage as theirs, composing
REQ-merge-content-inputs, REQ-merge-content-selection and REQ-merge-content-native-tree with the path's
attributes and selected low-level driver, empty labels, no favor and
no recursive rerere invocation.

**REQ-rerere-installed-input** (invariant): Conflict identity and replay
MUST consume the installed file after outbound conversion, retaining
its nonconflicting context in thisimage rather than reconstructing it
from content-merge regions or unconverted object bytes.

**REQ-rerere-replay-result** (behavior): A successful replay MUST return
the complete merged bytes and selected identity/variant as settlement
data, rather than blindly substitute postimage or settle merely
because a digest matched.

**REQ-rerere-read-only** (invariant): Identity calculation, resolution,
status, remaining, diff and stale inquiry MUST change no repository
state, including cache creation, thisimage files, timestamp refresh and
lock files, retaining only content merging's explicit command-driver
temporary-file and program effects when a command driver is selected.

**REQ-rerere-replay-use** (behavior): Installing a replay MUST explicitly
update the selected postimage's modification time through
REQ-filesystem-timestamp-set to the supplied current time before file
installation, reporting that store effect separately from file and
index changes.

**REQ-rerere-replay-failure** (behavior): A required image read or merge
failure MUST retain its error rather than be treated as a conflicted
trial or permission to try a different variant.

> Divergence: native replay treats unreadable preimage or postimage
> files as a failed variant trial and emits only a warning when updating
> a replayed postimage's modification time fails. Here an
> operational failure is observable as failure with completed effects.
> Native read-only setup with rerere.enabled=true can create rr-cache;
> these read-only operations never create it.

## Recording and worktree composition

**REQ-rerere-eligible** (behavior): Recorder discovery MUST select
unmerged regular-file paths with both stage two and stage three,
allowing stage one to be absent, leaving delete/modify, symbolic-link,
submodule and nonparseable binary conflicts unresolved and reported.

**REQ-rerere-capture** (behavior): A newly discovered parseable conflict
MUST try existing variants first and otherwise publish its normalized
preimage and track its selected variant, without creating a postimage.

**REQ-rerere-record-resolution** (behavior): A tracked path whose current
file has no recognized opening marker MUST publish those current
file bytes as the variant's postimage and remove the path from
tracking, independently of whether the user has staged that file.

**REQ-rerere-record-idempotent** (invariant): Repeating resolution
recording for the same tracked variant, resolved file and supplied
resolution time MUST leave the same postimage and tracking withdrawal,
including after a crash before completion was recorded, with already
withdrawn tracking a completed no-op rather than a new variant claim.

> Resolving a tracked file to `resolved\n=======\n` and running recorder
> scanning records those complete bytes as `postimage` and empties `MERGE_RR`.

**REQ-rerere-scan-malformed** (behavior): Recorder scanning of malformed
conflict markers MUST skip the path and discard its tracked variant's
preimage and postimage and tracking entry when present, reporting the
skip and completed removals without failing as malformed rerere data;
required storage failures remain failures.

> Replacing a tracked conflict with `<<<<<<< ours\nunterminated\n` causes
> recorder scanning to skip the path, remove its preimage and clear
> tracking without failing. Explicit identity computation instead returns
> malformed rerere data here, with no recorder side effects.

**REQ-rerere-recapture** (behavior): A tracked path that still has a
parseable conflict MUST be identified from its current hunks again,
discarding the superseded outstanding variant as native plain rerere
does before replay or fresh preimage capture.

**REQ-rerere-install** (behavior): Replayed bytes MUST be installed through
the worktree's snapshot-bound file writer and recorded transition as
already converted file bytes, with clean replay removing the path from
rerere tracking while leaving index
conflict stages intact unless autoupdate was explicitly selected.

**REQ-rerere-autoupdate** (behavior): Selected autoupdate MUST stage only
successfully replayed files through REQ-index-change-add-content,
REQ-index-change-add-publish-first and REQ-index-change-add-conflicted's conversions,
object publication and resolve-undo rules, without changing HEAD or
staging an unrelated manually edited path.

**REQ-rerere-stash-hook** (behavior, refines REQ-merge-worktree-stash-rerere): Stash
application MUST invoke the selected recorder after conflict
installation, capture its file, index and MERGE_RR effects in the same
transition, and replay saved effects on recovery instead of invoking
it again, retaining REQ-merge-state-stash-rerere and switch cleanup ownership.

**REQ-rerere-hooks** (behavior): Selected merge/commit, pick/revert,
rebase, am, apply and stash compositions MUST use REQ-merge-commit-rerere,
REQ-merge-sequence-rerere, REQ-patch-mail-rerere, REQ-patch-apply-rerere and REQ-merge-worktree-stash-rerere
at their conflict-installation and conclusion boundaries, with rerere
clear only on rebase skip/abort through REQ-merge-sequence-rerere-clear and am
skip/abort/quit through REQ-patch-mail-rerere-clear, merge abandonment instead
withdrawing tracking alone through REQ-merge-commit-rerere-clear, retaining those
slots' readiness, transition and recovery ordering.

**REQ-rerere-no-worktree** (invariant): Worktree-less merge and sequence
calls MUST leave recording publication to an explicit caller request,
without fabricating files, index stages or MERGE_RR.

**REQ-rerere-worktree-guarantee** (invariant): Recorder invocation and
clear MUST retain the owning installation, conclusion or control
transition's recoverable guarantee for worktree effects, preserving
rerere's errors and separately reporting completed cache effects under
REQ-rerere-record-guarantee or REQ-rerere-clear-guarantee, without rolling them
back after later failure or including them in the worktree's subject.

> Native Git invokes rerere on merge conflicts, failed
> cherry-pick/revert/rebase steps, failed am three-way fallback and
> resolved am continuation, post-commit conclusion, conflicted stash
> application, and conflicted three-way index patch application.
> A stash stop has no committing conclusion of its own.

## Inspection, clear and forget

**REQ-rerere-status** (behavior): Tracked-conflict inspection MUST return
structured tracked-conflict records in bytewise path order, each naming
the path, conflict identity and variant, without rescanning file markers
or claiming they are all still unresolved.

**REQ-rerere-remaining** (behavior): Unresolved-conflict inspection MUST
return structured path records for tracked paths except those with
resolved stage-zero index entries, plus unmerged index paths of kinds
rerere cannot handle, deduplicated in bytewise path order, without
reintroducing successfully replayed regular paths solely because their
index remains unmerged.

**REQ-rerere-diff** (behavior): Conflict-difference inspection MUST compose
line comparison and uncolored patch data between each tracked preimage
and its current working file, returning structured per-path comparison
and patch results rather than invoking an external diff program.

**REQ-rerere-clear** (behavior): Abandoning unresolved recordings MUST remove
unresolved variants named by current tracking, including their
`thisimage`, `postimage` and `preimage`, remove their identity directory
only when empty, and withdraw that tracking, retaining complete
`preimage`/`postimage` pairs and unrelated recordings without restoring
files or changing the index.

**REQ-rerere-forget** (behavior): Forgetting recorded resolutions MUST select
current conflicts by pathspec, reconstruct their stages from the index
or resolve-undo without publishing that reconstructed index, select the
first variant whose recorded resolution replays cleanly, remove its
`postimage`, replace its `preimage` with the reconstructed conflict and
track it again, leaving working files unchanged.

**REQ-rerere-forget-absent** (behavior): Forgetting a selected conflict that
has no replayable remembered resolution MUST fail as rerere resolution
absent, while an unmatched pathspec returns unchanged success.

**REQ-rerere-clear-guarantee** (invariant): Clearing and forgetting MUST execute
in ordered phases over variant changes and tracking publication, each variant
using durable `thisimage`,
`postimage` and `preimage` removals then empty-directory removal for
clearing, and `postimage` removal then `preimage` publication for forgetting,
with tracking last and every completed effect reported on failure.

**REQ-rerere-clear-recovery** (behavior): Recovery of a control transition
calling clear MUST run clear again against its remaining tracking
before completing the recorded tracking withdrawal and retiring the
transition, idempotently treating already absent preimages, other
removed images and MERGE_RR as completed removals, without a separate
clear-completion flag or recreating tracking to repeat the clear.

> Native rerere diff computes unified diffs directly in-process
> with three lines of context rather than spawning an external diff
> binary; the library returns structured line/patch data with those
> inputs. Divergence: native forget ignores per-path absent-resolution
> failures in its outer loop, whereas here `rerere resolution absent`
> retains failed and unattempted paths.

## Expiry and maintenance inquiry

**REQ-rerere-cutoffs** (behavior): Compatibility expiry MUST resolve
`gc.rerereResolved` and `gc.rerereUnresolved` against the supplied
evaluation time, trying configuration's signed integer conversion as
days first, computing evaluation time minus days times 86400, otherwise
using REQ-config-expiry's date conversion, with defaults 60 and 15 days
respectively and explicit cutoff choices taking precedence.

**REQ-rerere-cutoff-invalid** (behavior): A configured expiry value that
neither conversion accepts MUST fail as invalid configuration with
its key, source and original bytes rather than silently use a default.

**REQ-rerere-stale** (behavior): A variant MUST be stale exactly when its
postimage has a nonzero modification time from REQ-filesystem-timestamp-read
strictly before the resolved cutoff, or
that mtime is absent or zero and its preimage has a nonzero mtime
strictly before the unresolved cutoff; equality is retained and no
usable timestamp is not stale.

**REQ-rerere-expiry-stat** (behavior): Timestamp lookup MUST distinguish
absent images from failed metadata reads, propagating genuine read
failures rather than treating them as timestamp zero.

**REQ-rerere-expire** (behavior): Explicit expiry MUST examine all
recognized full-hash recording directories, recheck each variant's
staleness under the common-store lock file of REQ-rerere-no-new-lock,
shared with publication-by-rename writers and timestamp setters,
before durably removing its thisimage, postimage and preimage, then
remove only empty identity directories, preserving unrelated names
and fresh variants.

**REQ-rerere-expire-tracking** (invariant): Expiry MUST leave MERGE_RR
unchanged and apply the age rule even to a tracked variant, without
treating tracking as a retention root or deleting worktree files.

**REQ-rerere-expire-guarantee** (invariant): Expiry MUST execute per-entry over
the storage dependency's individual durable removals, reporting
completed image and directory removals, retained variants, failed
steps and unattempted items, without promising whole-cache rollback.

**REQ-rerere-sample** (behavior): Stale inquiry MUST count stale variants
across all valid full-hash identity directories in `rr-cache`, using the
same cutoffs and timestamp rule as expiry, and return that count without
authorizing deletion.

**REQ-rerere-sample-stop** (behavior): Inquiry given a positive threshold
MUST permit stopping once the count reaches that threshold while labeling
any early-stopped result as a lower bound and retaining count, cutoffs,
threshold and comparison as data.

**REQ-rerere-sample-absence** (behavior): An absent rr-cache MUST yield a
zero count without creation, with unreadable existing storage failing
inquiry rather than being reported as zero.

**REQ-rerere-maintenance** (behavior): The rerere-gc task MUST expose this
inquiry and expiry to [maintenance](maintenance.md), with
REQ-maintenance-rerere-measure deciding when it is due and REQ-maintenance-rerere
retaining these expiry effects and guarantees.

> Stale inquiry traverses all valid full-hash identity directories (40
> lowercase hex characters for SHA-1, 64 for SHA-256) in sorted order,
> stopping early once a positive threshold is reached rather than sampling
> a single prefix bucket.
>
> Divergence: native rerere expiry maps image metadata-read failures to
> timestamp zero and treats an unreadable `rr-cache` directory as not
> due during maintenance inquiry. Here missing images retain the native
> age rule, while storage damage cannot silently make work not due or
> authorize the unresolved cutoff.
> Divergence: native rerere cutoff loading falls back to 60 days
> (resolved) or 15 days (unresolved) whenever day-or-date configuration
> parsing fails, including an invalid configured value; translation here
> retains that error. Numeric zero means cutoff at evaluation time,
> whereas the date word `now` selects positive infinity.

## Endings

**REQ-rerere-success** (behavior): Success MUST return normalized identity
data or no conflict, a replay or decline, inspection/count data,
or an update summary naming identities, variants, images, timestamps,
paths, index changes and tracking changes, including unchanged cases.

**REQ-rerere-outcomes** (behavior): Operations MUST end in their specified
results, malformed rerere data, rerere resolution absent, invalid
porcelain options, invalid configuration, cancelled, or an error of a
required file-tree, object, index, rule, content-merge, comparison,
patch, worktree or operation-state dependency, including capability
missing, lock held, storage failure and outcome unknown only where
that dependency defines their cause.

**REQ-rerere-precedence** (behavior): Worktree requests MUST apply
worktree admission precedence, then initially invalid options, hash/variant
and path inputs, then already-raised cancellation before reads, with
state readiness and dependency admission preceding changing steps.

**REQ-rerere-live** (behavior): Operations MUST return their specified
results for finite valid inputs when needed images and state decode,
required dependencies meet their success conditions, locks arrive
within their bounds and cancellation remains unraised, including
disabled, no-conflict, no-match, decline and empty-expiry results,
with forget additionally requiring a remembered resolution for each
selected conflict.

**REQ-rerere-cancel** (behavior): Cancellation MUST stop before the next
nonessential dependency demand, finishing an entered atomic
publication's durability work and reporting completed cache effects
and any retained worktree transition under its own guarantee.

**REQ-rerere-error-data** (behavior): Failure MUST retain operation, path,
identity, variant, offending field, underlying cause, completed
changes and unknown outcomes as data, with the two rerere-specific
error kinds distinguishable from every other kind.

**REQ-rerere-finite** (behavior): Every request MUST finish for finite
inputs when providers finish or cancellation stops them, releasing
owned streams and locks and leaving no background activity.
