# Creating commits and tags

Core Tier 1 commit and tag creation (`merge`) need no staging index, worktree,
or `.git` sequencer state files. They compose the Tier 1
[builders](../object/builders.md),
[signatures](../object/signatures.md) (`object/signature`),
[object stores](../object/store.md), and narrow reference-update capabilities
(which a [repository](../repository/assembly.md)'s object and reference store
views satisfy directly without `merge` importing `repository`),
powering both direct commit/tag creation and stateless single-step
cherry-pick, revert, and rebase-step commit assembly. Configuration-key
translation lives in Tier 3 (`config/repo`), and ambient machine environment or hook subprocess
execution lives in Tier 3 (`host`). The native baseline is
the pinned Git oracle. Worktree operations (`worktree`) supply their tree and parents and
refine the publication boundary with their own index and operation state.

## Terminology

**commit preparation** (term): resolving commit inputs, checking and
cleaning the message, building and optionally signing a commit, then
returning its in-memory commit object without persisting it to the
object store or moving a reference.

**empty commit refused** (term): the error kind whose cause is an
unallowed commit with the same tree as its sole parent, or a root
commit with the empty tree, outside a merge conclusion.

**empty message refused** (term): the error kind whose cause is a
commit or annotated-tag message judged empty after cleanup when empty
messages are not allowed, or an empty `amend!` body under the message
checks below; its data distinguishes empty message and empty amend body.

**hook refused** (term): the error kind whose cause is a pre-commit,
prepare-commit-msg, commit-msg, pre-rebase, applypatch-msg or
pre-applypatch function reporting failure; its data includes the hook
role, original failure and captured output.

**invalid commit options** (term): the error kind whose cause is an
unknown cleanup or commit context, an invalid comment prefix, an
absent required expectation, or inconsistent amend or merge context.
Squash combined with an explicit commit request or a resolved
no-fast-forward mode is also such a cause, as are the incompatible
partial-commit choices below.

**message function failed** (term): the error kind whose cause is a
message-cleanup function reporting failure other than cancellation; its
data names the function role and original failure.

## Inputs and results

**REQ-merge-commit-inputs** (structural): Commit creation MUST take narrow
object-store (reader and persister) and reference-store
(reader and updater) capabilities, root tree (or tree id), ordered parent
commits (or parent ids), author and committer identities and times,
caller-supplied message bytes and provenance, optional fixup-message context,
cleanup function and mode, optional signer, extra headers,
encoding, empty-commit and empty-message permissions, hook functions, signoff,
operation context, target reference and expectation, reflog history values,
cancellation and optional event sink, without spawning an interactive editor
or generating `#`-prefixed status templates.

**REQ-merge-commit-resolved** (structural, refines REQ-host-core-resolved): Commit
preparation and publication on repository parts MUST consume resolved
identities, times and options, with ambient environment and configuration
consulted only by the Tier 3 composition (`config/repo`, `host`) resolving omitted inputs before those operations.

**REQ-merge-commit-identity** (behavior, refines REQ-config-identity): An omitted
author, committer or required history identity MUST be obtained from
the supplied identity resolver, failing as no identity when unavailable.

**REQ-merge-commit-time** (behavior, refines REQ-host-clock): An omitted recorded
time MUST come from the supplied clock, with no implicit host clock fallback.

**REQ-merge-commit-like-identity** (behavior): Core commit and tag operations MUST
accept resolved person-identity values directly, while Tier 3 compatibility
identity resolution (`config/repo` + `host`) uses explicit role values
before the matching `GIT_AUTHOR_*` or `GIT_COMMITTER_*` values, then
`author.name`/`author.email` or `committer.name`/`committer.email`, then
`user.name`/`user.email`, then git's permitted `EMAIL` and
system-identity fallbacks, respecting `user.useConfigOnly` and native
`syntax/gitdate` date parsing.

**REQ-merge-commit-result** (behavior): Successful creation MUST return the
commit id and an outcome summary distinguishing object persistence
and any translation pairs, reference changes and history
entries, together with post-operation hook reports.

**REQ-merge-commit-prepare-result** (behavior): Successful preparation MUST
return the built commit id, resolved fields, final message, hook
reports and immutable in-memory commit object without claiming object
persistence or a reference change.

**REQ-merge-commit-prepare-inputs** (structural): Preparation MUST accept the
resolved creation inputs except reference, expectation, history,
post-publication notifications and writable object/repository inputs,
using an explicit hash format and read-only source/translation dependencies
to prepare unreferenced commits without a dummy reference or writable
object store.

**REQ-merge-commit-resolved-conflicts** (structural): Core commit preparation
and stateless single-step replay (cherry-pick, revert, and rebase step) MUST
accept any valid tree — including a tree assembled directly in memory
by resolving index-free structured conflict descriptors from tree or commit
merges via copy-on-write tree modification without staging-index
stages or `<<<<<<<`/`=======`/`>>>>>>>` blob-marker scanning — while refusing
unmerged index stages belongs strictly to index-backed worktree commit
compositions.

**REQ-merge-commit-stateless-replay** (behavior): Stateless single-step
cherry-pick, revert and rebase-step commit operations MUST compose
index-free [tree merging](trees.md) and in-memory commit preparation
directly over object-reader and commit capabilities with zero
`.git/CHERRY_PICK_HEAD`, `.git/REVERT_HEAD`, `.git/MERGE_HEAD`,
`.git/rebase-merge/` or `.git/sequencer/` state-file I/O, returning either the
resulting tree and prepared/reused commit when clean or the
partial tree and structured conflict descriptors when conflicted.

**REQ-merge-commit-prepare-stage** (structural): Preparing and persisting MUST be
available as an explicitly selected composition, returning the prepared
commit and object-persistence record without applying a reference update.

**REQ-merge-commit-build** (behavior): Preparation MUST use the commit builder's
field order, identity encoding, extra-header admission and exact
message-byte rules, retaining ordered parents without deduplication.

**REQ-merge-commit-encoding** (wire): The commit's encoding header MUST be
absent for UTF-8, including git's case-insensitive UTF8 spelling, and
otherwise contain the resolved commit encoding, without transcoding
the caller's message bytes in the core operation.

**REQ-merge-commit-like-utf8** (wire): With UTF-8 commit encoding, like-git
composition MUST apply native Git's UTF-8 repair to the whole unsigned
commit content it built, identities, extra headers and message alike,
and to the squash-onto commit, before signing: preserve accepted UTF-8
sequences and replace each offending byte by its Latin-1 code point
encoded as UTF-8, repeating native validation, including its rejection
of surrogates, overlong sequences and Unicode noncharacters.

**REQ-merge-commit-encoding-notice** (behavior): A like-git UTF-8 repair MUST
return a structured encoding-repair warning as result data identifying
the affected message without writing to standard streams.

> With UTF-8 encoding, native commit-tree given `caf\xe9\n` stores
> `caf\xc3\xa9\n` and warns. The core preserves the former bytes;
> the like-git message step supplies the latter to the same builder.

**REQ-merge-commit-config** (behavior): Core Tier 1 commit preparation and
creation MUST accept plain-value typed options (whose uninitialized defaults
mean literal off/`false`/`0` without tri-state option pointers, paired with
explicit default option constructors) and signer values without `git config`
key names, while Tier 3 compatibility translation (`config/repo`) maps `i18n.commitEncoding`, `commit.cleanup`,
`commit.gpgSign`, `user.signingKey`, `gpg.*`, hook selection and
comment-prefix settings into explicit typed options, with explicit options
overriding configuration and no core config lookup.

**REQ-merge-commit-sign** (behavior): Requested signing MUST follow the
signature contract, using dual-format signing when translation is on
and returning only successfully built and signed content as an artifact,
with staging a separate operation.

**REQ-merge-commit-empty** (behavior): With empty commits disallowed, preparation
MUST refuse the empty-commit cause after obtaining the necessary parent
tree, exempting a merge conclusion even when its tree equals its first
parent's tree.

**REQ-merge-commit-empty-default** (behavior): Ordinary commit creation MUST
default both empty-commit and empty-message permissions to false.

## Messages and hooks

**REQ-merge-commit-cleanup-seam** (structural): A cleanup function MUST take
message bytes, the resolved cleanup mode and comment prefix, and return
replacement message bytes or failure, without receiving publication or
reference-update authority.

**REQ-merge-commit-cleanup-modes** (behavior): Ready-made cleanup MUST offer
`verbatim` (the uninitialized default, preserving message bytes unchanged),
`whitespace`, `strip`, `scissors` and `default`, with explicit default commit
option constructors selecting `default` (which resolves to `whitespace` when
no interactive editor participates).

**REQ-merge-commit-whitespace** (wire): Whitespace cleanup MUST remove trailing
git whitespace (SP, HT, LF and CR, excluding VT and FF) from each line,
remove leading and trailing empty lines, collapse consecutive empty
lines to one, preserve nonempty lines' leading whitespace and terminate
nonempty output with LF.

**REQ-merge-commit-strip** (wire): Strip cleanup MUST apply whitespace cleanup
while dropping lines beginning at byte zero with the resolved comment
prefix, without treating an indented prefix as a comment.

**REQ-merge-commit-verbatim** (wire): Verbatim cleanup MUST return the message
bytes unchanged, including its final-LF fact.

**REQ-merge-commit-scissors** (wire): Explicit scissors cleanup MUST discard the
first complete cut line and everything after it before whitespace
cleanup, where the line is the comment prefix, one space and
`------------------------ >8 ------------------------` followed by LF.

**REQ-merge-commit-comment** (behavior): Core cleanup MUST accept a resolved
comment-prefix string (required to be nonempty, NUL-free and LF-free when a
comment-aware mode such as `strip` or `scissors` is selected, and supplied as
`#` by explicit default commit options), while Tier 3 `config/repo`
compatibility translation maps `core.commentString` and `core.commentChar` in
native configuration order, including native auto selection from `#;@!$%^&|:`
against the message, refusing invalid values as invalid commit options.

**REQ-merge-commit-message-empty** (behavior): After final cleanup, a commit
MUST fail as empty message refused when empty messages are disallowed
and only whitespace and `Signed-off-by:` lines remain, except that
any nonzero byte length is nonempty in verbatim mode.

**REQ-merge-commit-amend-body** (behavior): With empty messages disallowed,
fixup-message creation whose final subject starts with `amend! ` MUST
refuse as empty message refused with empty-amend-body data when the
body after the subject is empty under REQ-merge-commit-message-empty.

**REQ-merge-commit-footer-append** (wire): Appending a signoff or origin line MUST
complete the line preceding the insertion point with LF and append the
supplied line and LF, the insertion point being the end of the message
for an origin line and, for a signoff, the start of any trailing
comment block or cut section the clean-up would ignore, with no
separator added for an existing native conforming footer; otherwise
origin adds one LF, while signoff adds only the LFs needed for the text
before its insertion point to end in two LFs, using two for an empty
message.

**REQ-merge-commit-signoff** (wire): Requested signoff MUST append
`Signed-off-by: Name <email>` and LF using the resolved committer,
before prepare-commit-msg under REQ-merge-commit-footer-append, without
duplicating an identical final signoff line.

**REQ-merge-commit-hook-inputs** (structural): Hooks MUST receive cancellation
and immutable commit context containing tree, parents, identities,
times, operation kind and message provenance; pre-commit returns
acceptance or failure, prepare-commit-msg and commit-msg additionally
receive and may replace message bytes, and post-commit receives the
published id and completed outcome summary.

**REQ-merge-commit-hook-order** (behavior): Ordinary creation MUST run
pre-commit, initial message assembly and preliminary cleanup,
prepare-commit-msg, commit-msg, final cleanup and message
checks, building and signing, object persistence, reference
batch, then post-commit, in that order.

**REQ-merge-commit-message-source** (behavior): Prepare-commit-msg context MUST
distinguish explicit message, template, merge, squash and reused commit
provenance values, carrying the old commit id for reuse or amend,
corresponding to git's `message`, `template`, `merge`, `squash` and
`commit` hook arguments.

**REQ-merge-commit-hook-refusal** (behavior): A failing pre-publication hook MUST
end creation as hook refused before persisting its commit
or asking a reference batch.

**REQ-merge-commit-no-verify** (behavior): The no-verify value MUST skip only
pre-commit and commit-msg, retaining prepare-commit-msg and
post-commit; explicit per-role skips are reported as such.

**REQ-merge-commit-post-hook** (behavior): Post-commit failure MUST be returned
as a post-operation report beside successful creation, without
claiming the commit was refused or undoing its reference change.

**REQ-merge-commit-programs** (behavior, refines REQ-host-program-refused): A
like-git hook adapter MUST obtain program permission before starting
its hook script, reporting program refused at that step when permission
is absent and the step was not explicitly skipped.

**REQ-merge-commit-post-permission** (behavior): A creation composition MUST check
selected post-commit and post-rewrite program permissions before persisting,
so denial refuses before persistence while an allowed post program's
later execution failure remains a post-operation report; independent
preparation selects no post-publication program.

**REQ-merge-commit-own-hooks** (behavior, refines REQ-host-own-function): Caller
functions MUST run without consulting program permission.

**REQ-merge-commit-hook-containment** (invariant): Hook answers MUST alter only
the supplied message where that role permits replacement, with the
builder checking those bytes before object persistence.

> Core callbacks have no index to rewrite. A worktree adapter supplies
> native hook arguments and index context. Arbitrary side effects of
> caller code or an explicitly permitted program are not rolled back.
> Amendment additionally has native post-rewrite notification; it is
> separate from the four ordinary commit hooks.

## Publication and amendment

**REQ-merge-commit-publish** (behavior): Creation MUST persist the prepared commit
and any unpersisted child objects to the object store
successfully before requesting the reference change in one reference or
repository batch carrying its explicit expectation and history data.

**REQ-merge-commit-first** (behavior): A first commit creating its branch MUST
use the no-reference expectation, preserving already exists if another
writer creates that branch first.

**REQ-merge-commit-expectation** (behavior): A failed expectation MUST retain
the batch's wrong old value, wrong old target, does not exist or
already exists ending without retrying, changing the expectation or
deleting published objects.

**REQ-merge-commit-protect** (behavior, refines REQ-repository-batch-protect): A core
commit MUST retain checked-out-branch protection, with no own-update
exemption merely because it names the current branch; only a worktree
composition advancing its HEAD can supply that exemption.

**REQ-merge-commit-amend** (behavior): Amendment MUST use the old tip's ordered
parents, old tip as the update expectation, and its author and author
time unless explicitly replaced or reset, together with a newly
resolved committer and committer time.

**REQ-merge-commit-amend-fields** (behavior): Amendment MUST preserve the old
message unless explicitly replaced and preserve admitted extra headers
in order, excluding old signatures, applying the new signing request
independently.

**REQ-merge-commit-reset-author** (behavior): Reset-author MUST replace the
inherited author and author date with newly resolved author values,
without changing the amendment's parent or expectation rules.

**REQ-merge-commit-rewrite-hook** (behavior): Successful amendment MUST offer
post-rewrite notification carrying `amend` and the old/new id pair,
skipped only by its own explicit skip, reporting its failure without
refusing the completed commit.

**REQ-merge-commit-orig-head** (behavior): Creation MUST leave `ORIG_HEAD`
unchanged except for an explicitly reference-bound staged worktree-less
rebase finish, whose final batch
records the rebased branch's original tip, the one point at which that
form alters references; a rebase in a worktree writes it at its start,
as the worktree operations specification says, and never at its
finish.

> Git writes `ORIG_HEAD` when a merge starts, once its heads resolve,
> fast-forward and refused merges included, and never when a merge is
> concluded by a commit; the worktree operations specification places
> it at the start. Reset and am write it in their own specifications.
> Core commit does not infer a reset or merge start from parent count
> and never writes AUTO_MERGE or operation-state files.

**REQ-merge-commit-no-maintenance** (invariant, refines REQ-operations-no-implicit):
Creation MUST perform no implicit commit-graph write, cache write,
collection, maintenance or network fetch.

## Commit-time index preparation

**REQ-merge-commit-preparation-modes** (structural): Candidate-based commit composition
MUST expose ordinary snapshot preparation and explicitly exclusive managed
preparation as distinct direct selections, with ordinary preparation
retaining immutable inputs and checking captured expectations at application
without requiring a held index or writable object store
for independent preparation under REQ-merge-commit-prepare-inputs.

**REQ-merge-commit-held-index** (invariant): Explicitly exclusive managed preparation,
including a worktree commit selecting content through candidate-staging
callbacks, path-only selection or pathspec operands, MUST hold
the index's replacement exclusion from its snapshot through conclusion,
compute edits against an unpublished candidate instead of replacing the
live index during selection, and discard that candidate on selection,
message, hook, preparation or reference-update refusal, preserving the
live entries and files, with persisted objects separately reported.

**REQ-merge-commit-held-staging** (behavior): Exclusive preparation MUST acquire the
required index and worktree locks in the directory lock order
before the protected index snapshot, then prepare and persist required
content (and derive any required translation pairs when translation is active)
without reacquiring those locks or bypassing object identity checks or the
normal explicit persistence and reference sequence.

**REQ-merge-commit-held-callbacks** (structural): Selection, hook, signer and
conversion callbacks used by exclusive preparation MUST have their held
index/worktree exclusions declared in
their invocation contract, receive only the authority their role permits,
and retain the architecture's synchronous lifecycle, read access and
write-reentry prohibition, with accepted bytes and decisions retained rather
than rerun after a later persistence or reference failure.

**REQ-merge-commit-held-preparation-endings** (invariant): An exclusive commit
composition MUST release its acquired locks
on every returned ending, preserve borrowed providers and unrelated staged
content, release or explicitly transfer owned private content with cleanup
failures observable, and report completed or uncertain persistence and
reference/index effects under their existing recovery guarantees rather than
return live mutation locks as part of a stopped preparation result.

**REQ-merge-commit-held-preparation-evidence** (behavior): Conformance MUST distinguish
ordinary snapshot preparation followed by changed-state refusal from
exclusive protected selection, exercising newly prepared blob/tree/commit
content, retained hook/signer results, concurrent object persistence,
waiting collection, callback read/reentry behavior, cancellation
and failures before and after persistence, with no lock reacquisition,
borrowed-state destruction or implicit expansion to fetch/pack receipt,
including invalid/released scopes with initial cancellation,
cleanup failure after mutation exclusion ends and preflight refusal of an
ownership capability unable to provide that ending.

**REQ-merge-commit-held-index-install** (behavior): Successful commitment MUST
install the held candidate as its single atomic index replacement only
after the commit's reference transition, joining the HEAD
transition under REQ-merge-worktree-conclude-base and the
recorded conclusion's recovery guarantee, with hooks reading the
commit-input index and the like-git adapter supplying its unpublished
path as GIT_INDEX_FILE, releasing all holds on every ending.

**REQ-merge-commit-only-index** (behavior): Path-only or pathspec-scoped commit
without staged-entry inclusion MUST prepare its commit-input index from
HEAD's tree, empty when unborn, updated with selected tracked paths'
current file content and deletions, and its held install candidate from
the original index with those same path edits, preserving unrelated
staged entries; both use REQ-merge-commit-held-index and REQ-merge-commit-held-index-install,
with partial commits during merge, cherry-pick or rebase conclusion
refused as invalid commit options and an empty path-only selection
admitted for amend or an explicitly allowed empty commit as native
commit does.

## Squash merge composition

**REQ-merge-commit-squash-inputs** (structural): Squash merging MUST take the
worktree merge inputs, selected tree strategy and typed merge options,
and participating heads, compose worktree merge's admission, base,
ORIG_HEAD and overwrite checks, and reject an explicit commit request
or a resolved no-fast-forward mode combined with squash mode as invalid
commit options (with compatibility translation mapping `merge.ff=false`
and `branch.<name>.mergeOptions` into typed merge options after
explicit-option precedence), and an unborn `HEAD` as operation
precondition failed.

**REQ-merge-commit-squash-install** (behavior): A squash merge MUST install the
same merged index and files as the selected merge, including conflict stages
and opted-in `merge/text` conflict-marker content (or unresolved tentative
side content when marker presentation is not selected) when unresolved,
without creating a commit or moving HEAD, including when the merge could
otherwise fast-forward, with up-to-date input changing no files.

**REQ-merge-commit-squash-state** (behavior): Squash installation MUST write
SQUASH_MSG under REQ-merge-state-squash-message except on an up-to-date return,
create no MERGE_HEAD, and on conflict also write MERGE_MSG with native
conflict hints and, for ort, AUTO_MERGE under REQ-merge-worktree-auto-merge, running
the selected rerere recorder through REQ-merge-commit-rerere, with
no ready merge operation requiring continuation and status reporting
ordinary dirty or unmerged paths rather than a merge in progress.

**REQ-merge-commit-squash-conflict-message** (wire): Conflicted squash MERGE_MSG
MUST contain the native conflict-hint block, with the default comment
prefix giving `\n# Conflicts:\n` followed by `#\t<path>\n` for each
conflicted path, using native path quoting and configured comment
prefix rather than adding the normal merge subject.

**REQ-merge-commit-squash-message** (behavior): The next ordinary worktree commit
MUST use SQUASH_MSG as its default message and squash hook provenance
when no higher-precedence explicit message source applies, prepending
its bytes to MERGE_MSG when that file also exists, with hook source
`squash` for that concatenation,
use only the ordinary base parent, refuse remaining unmerged entries,
and remove SQUASH_MSG, MERGE_MSG and AUTO_MERGE after successful
commitment as native commit does.

**REQ-merge-commit-squash-post-hook** (behavior): A completed squash installation
MUST invoke the selected post-merge hook with squash flag one, encoded
as argument `1` by the like-git adapter, under commit's program
permission and post-operation failure rules, without invoking it for
an up-to-date return, and including installation with conflicts.

**REQ-merge-commit-squash-guarantee** (invariant): Squash composition MUST advance
in ordered phases across the recorded merge-start ORIG_HEAD update, object
persistence, checkout's atomic-or-phased index/file installation
and state-file publication, AUTO_MERGE and selected recorder effects
under their owning guarantees, reporting every completed step and
dependency error, with no invented persistent squash operation kind.

**REQ-merge-commit-squash-endings** (behavior): Squash merging MUST return
up-to-date, installed or installed-conflict data when its finite inputs
pass admission and dependencies succeed without cancellation, otherwise
invalid commit options, cancelled or the required worktree merge,
checkout, state-file, index, object-store or repository error, retaining
each dependency's preflight and recovery precedence.

## Worktree recorder slot

**REQ-merge-commit-rerere-input** (structural): Worktree merge installation and
commit conclusion MUST accept an explicit optional rerere recorder
and its resolved inputs, with no recorder invocation in worktree-less
commit preparation or object publication.

**REQ-merge-commit-rerere** (behavior): A selected recorder MUST run after
conflicted merge installation and, at manual worktree commit conclusion
with resolved files, only after the conclusion's reference update,
capturing its index, file and MERGE_RR effects in the owning transition
before publishing those effects under REQ-rerere-worktree-guarantee and
recording in the transition state (`REQ-merge-state-private-transition`) that it
ran, with sequence-driven conclusions using their sequence or mail
recorder slot instead of a second call here.

**REQ-merge-commit-rerere-recovery** (behavior): Recovery of a manual committing
conclusion with a selected pending recorder MUST run it once the
recorded reference update has completed, relying on
REQ-rerere-record-idempotent for repeated recording of the same
resolved file; if the transition state records that the recorder already
ran, recovery replays the saved effects without invoking the recorder again.

**REQ-merge-commit-rerere-clear** (behavior): Merge abandonment MUST withdraw
MERGE_RR through its recorded native-file transition after abandonment
checks pass, without calling rerere clear or removing cache images,
making the withdrawal durable before removing the operation's state.

## History wording

The following strings are wire data. S is the commit message's first
line, not a subject reconstructed by joining its first paragraph.
Generated messages normalize whitespace before entering the batch;
an initial blank line can consequently yield just `commit:`.

**REQ-merge-commit-history-normalize** (wire): Generated history messages MUST
trim leading and trailing git whitespace (SP, HT, LF and CR, excluding
VT and FF) and replace each internal run of those bytes with one space,
before reference-history admission, without changing an explicitly
supplied history message.

**REQ-merge-commit-history-commit** (wire): Default commit history MUST use the
following action followed by `: ` and S, selected by the supplied
operation context in initial, amend, merge, cherry-pick conclusion,
rebase conclusion, ordinary order.

- Initial: `commit (initial)`.
- Amendment: `commit (amend)`.
- Manual merge conclusion: `commit (merge)`.
- Manual cherry-pick conclusion: `commit (cherry-pick)`.
- Manual rebase-pick conclusion: `commit (rebase)` when native context
  has matching CHERRY_PICK_HEAD and REBASE_HEAD during rebase.
- Ordinary commit, including manual revert conclusion: `commit`.

> A rebase directory alone does not select commit (rebase). A manual
> commit during an ordinary conflicted rebase with no CHERRY_PICK_HEAD
> uses commit; continuing a rebase supplies rebase (continue) instead.

**REQ-merge-commit-history-replay** (wire): Sequencer-created commits MUST use
`cherry-pick: S`, `revert: S`, or `rebase (I): S`, where I is pick,
reword, edit, squash, fixup, merge or continue for the executing step,
and reuse by fast-forward uses `cherry-pick: fast-forward` or
`rebase: fast-forward` instead of manufacturing a commit entry.

**REQ-merge-commit-history-rebase** (wire): Rebase transition history data MUST
use `rebase (start): checkout O` at its detach to onto spelling O,
`rebase (reset): 'L'` for reset argument L,
`rebase (label) 'L'` for a worktree label's history when selected by
history policy, including `core.logAllRefUpdates=always`,
`rebase (finish): B onto H` for full branch name B (`refs/heads/...`)
and full onto id H, `rebase (finish): returning to B` for HEAD, and
`rewritten during rebase` for an update-ref target.

**REQ-merge-commit-history-override** (behavior): An explicit history message
MUST replace the generated message, with like-git `GIT_REFLOG_ACTION`
instead replacing the action prefix before the native suffix is added.

**REQ-merge-commit-history-policy** (behavior): Creation MUST supply history
identity and time when its update requires an entry or repository
history policy selects one, leaving unchanged updates without entries
under REQ-repository-batch-history.

> Worktree rebase has distinct start, step and reset updates. A
> worktree-less finalization does not request synthetic history-only
> replays of those transitions; its selected effects are the final updates.
> Explicit history append remains a separate reference operation. The branch update carries
> separate branch and HEAD finish messages under REQ-reference-batch-history.
> The [worktree operations](worktree.md) form writes git's per-step
> entries; [sequences](sequence.md) states the final-batch differences
> for rebase, cherry-pick and revert.

## Tags

**REQ-merge-commit-tag-inputs** (structural): Tag creation MUST accept target id,
tag name, reference expectation, lightweight or annotated form,
caller-supplied message and cleanup values, optional signer, tagger and
time, extra headers, history policy and override, cancellation and a
writable object store when building an annotated tag.

**REQ-merge-commit-tag-light** (behavior): Lightweight creation MUST perform only
the repository reference batch, pointing `refs/tags/<name>` at the
given target with its supplied expectation, without building an object
or requiring a tagger when no history entry records an identity.

**REQ-merge-commit-tag-annotated** (behavior): Annotated creation MUST resolve
the tagger, read the target's actual object type, build through the tag
builder, optionally sign into an immutable tag object, persist it to the
object store, then
set the tag reference to the tag object's id in a repository batch.

**REQ-merge-commit-tag-prepare** (structural): Annotated-tag preparation MUST be
independently callable with resolved fields and read dependencies,
returning its tag object without requiring a writable object store or
reference target.

**REQ-merge-commit-tag-cleanup** (behavior): Annotated-tag cleanup MUST offer
`verbatim` (the uninitialized default), `whitespace` and `strip` (supplied by
explicit default annotated-tag option constructors) with the commit byte
rules, refusing other named tag cleanup modes as invalid commit options.

**REQ-merge-commit-tag-empty** (behavior): An annotated tag MUST require
caller-supplied message bytes, accepting an explicitly allowed empty
message and refusing an empty cleaned message as empty message refused
when empty messages are disallowed.

**REQ-merge-commit-tag-history** (behavior): Core tag creation MUST accept a
plain-value typed history-recording policy, while Tier 3 `config/repo`
compatibility translation maps `core.logAllRefUpdates` and the typed
create-reflog option so that tag creation appends to an existing log and
otherwise creates one only for an explicit create-reflog request or
`core.logAllRefUpdates=always`, not for `true`, with the native unset default
`true` for a worktree repository and `false` for a bare one.

**REQ-merge-commit-tag-history-text** (wire): A generated tag history message
MUST be `tag: tagging A (D)`, with A the supplied unique abbreviation
of the original target, D the target commit's subject followed by
`, YYYY-MM-DD` in UTC from its committer date, or `tree object`,
`blob object` or `other tag object` for those target types.

> Annotated and lightweight creation describe the original target,
> not the newly built tag. Tag reference-history existence and entries
> are compared directly from the reference store's history records.

## How operations end

**REQ-merge-commit-guarantee** (invariant, refines REQ-operations-guarantee-named):
Creation MUST provide a multi-step guarantee (or an atomic guarantee when an
explicit cross-store atomic transaction capability is supported and
selected): preparation checks before object persistence, object
persistence's atomic guarantee, then the reference or
repository batch's atomic or multi-step guarantee, with reference state
unchanged until the batch and persisted objects permitted to remain when
that batch fails outside a cross-store atomic transaction.

**REQ-merge-commit-prepare-guarantee** (invariant): Preparation MUST refuse all
its field, message and hook checks before returning a prepared object,
changing no public object store or reference under any
ending, with selected callback effects reported separately.

**REQ-merge-commit-prepare-precedence** (behavior): Independent preparation MUST
check initially detectable field/option errors before initial cancellation,
then cancellation before reads or callbacks, without testing a writable
store's lifecycle when no persistence operation was requested.

**REQ-merge-commit-outcomes** (behavior): Preparation or creation MUST end in
its specified result, no identity, empty commit refused, empty message
refused, hook refused, invalid commit options, message function failed,
program refused, cancelled, or an error permitted by a required object
read, builder, signature, translation,
object persistence or repository batch,
each only when its defined cause is present.

**REQ-merge-commit-error-data** (behavior): Failure MUST carry its phase,
responsible input or hook, built id when available, persistence state when
persistence was selected and explicit absence otherwise, and
completed or unknown persistence and batch outcomes, preserving each
dependency's original kind and data.

**REQ-merge-commit-precedence** (behavior): Creation MUST reject initially detectable
invalid options,
builder format mismatches and reference-name errors first, then already
raised cancellation before identity resolution, reads or callbacks,
preserving a dependency's own precedence once that dependency is asked.

**REQ-merge-commit-live** (behavior): An operation MUST succeed when its
options, fields, message and empty rules pass, required identities
exist, callbacks accept with admissible answers, reads and all
required signing, persistence and batch operations succeed, and
cancellation remains unraised.

**REQ-merge-commit-finite** (behavior): Each operation MUST finish for finite
inputs once required functions, programs and storage answer or fail
or cancellation stops them.

**REQ-merge-commit-cancel** (behavior): Observed cancellation MUST stop before
the next non-cleanup request, preserving any completed object persistence
and following persistence or batch point-of-no-return rules once entered.

**REQ-merge-commit-release** (behavior): Every ending MUST release owned
per-call streams, locks and program resources, leaving no owned program
running and retaining completed changes
and the declared lifetimes of resources transferred to returned objects.

## Interoperation

**REQ-merge-commit-native** (behavior): For builder-admitted fields, matching
cleanup and successful hook answers, encoding, signing inputs and
fixed identities and times, like-git creation MUST produce native
Git's commit or tag bytes and ids, including REQ-merge-commit-like-utf8's
message repair, subject to inherited builder and signature admission
differences and translation's dual-signature contract.

> Native conformance compares built commit and tag object bytes,
> object ids, reference updates and reference-history messages against
> the pinned Git oracle across initial, ordinary, amend, merge, cherry-pick, revert
> and rebase commit contexts and across lightweight and annotated tags
> under each `core.logAllRefUpdates` and create-reflog policy, matching
> locale, comment prefix, encoding and caller-supplied message bytes.
> Script containment, explicit publication and checked-out-branch
> protection retain their governing specifications' differences.
