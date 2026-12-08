# Operation state in a directory

This realises [operation state](worktree.md) in native Git's on-disk
state files. Paths are relative to the
[worktree repository directory](../worktree/directory.md), including
`worktrees/<id>/` for a linked worktree. The common directory is not a
substitute. Native reference values use the selected reference view,
not assumed loose files. The conformance baseline is the pinned Git oracle
across merge, commit, rebase, patch-mail, bisection and worktree-status
operations.

## Reading and detection

**unknown operation in progress** (term): the error kind caused by
recognizable operation-state files whose version, command, option
or combination cannot be interpreted safely by the state-file codecs,
distinct from a malformed encoding of a supported record.

**REQ-merge-state-location** (wire, refines REQ-worktree-directory-operation-paths): Native
state files MUST occupy the selected
worktree's repository directory.

**REQ-merge-state-id** (wire): A native full-id line MUST contain lowercase
hexadecimal in the repository's storage hash format followed by LF,
with no padding, accepting SHA-1 and SHA-256 at their respective widths.

**REQ-merge-state-native-detection** (behavior): Reading native state MUST
apply native worktree-status detection precedence: `MERGE_HEAD` signals
merge and also checks rebase (`rebase-apply` before `rebase-merge`);
otherwise `rebase-apply` precedes `rebase-merge`, then a resolvable
`CHERRY_PICK_HEAD`; `BISECT_LOG` and a resolvable `REVERT_HEAD` are
checked independently, and `sequencer/todo`'s leading `pick` or `revert`
action supplies an active cherry-pick or revert sequence (with no
current-step head id) when the corresponding step head was not already
detected.

**REQ-merge-state-rebase-detection** (behavior): A rebase-apply directory MUST
denote am when applying exists and apply-backend rebase otherwise;
rebase-merge denotes rebase, interactive when interactive exists.

**REQ-merge-state-detection-complete** (behavior): The decoded record MUST
retain nested head files even where native status gives the rebase
display precedence, with bisection represented independently.

**REQ-merge-state-native-phase** (behavior): An interpretable native state-file
record on disk MUST read as ready with native provenance and no invented
before-images.

**REQ-merge-state-incomplete** (behavior): Missing fields required to interpret
a detected operation MUST fail as corrupt, naming the detected kind
and missing path, rather than report that no operation is in progress.

**REQ-merge-state-unknown** (behavior): An unknown operation in progress MUST
be reported with its paths and unsupported feature, preserving every
file and preventing automatic cleanup or continuation.

**REQ-merge-state-read-only** (invariant, refines REQ-worktree-reads): Detection and
decoding MUST neither create a lock or record nor source a shell
script, refresh the index or delete unrecognized files.

> REBASE_HEAD or AUTO_MERGE alone is not operation detection. Native
> rebase finish can leave REBASE_HEAD behind, and a refused merge can
> leave AUTO_MERGE. Neither proves a live rebase or merge.

## Merge and current-step files

**REQ-merge-state-merge-head** (wire): MERGE_HEAD MUST contain one full-id line
per other head in native order, retaining an annotated tag object's
id where native merge records the tag rather than its peeled commit.

**REQ-merge-state-merge-mode** (wire): MERGE_MODE MUST contain exactly `no-ff`
without LF when fast-forward is forbidden, otherwise zero bytes.

**REQ-merge-state-merge-message** (wire): MERGE_MSG MUST contain the prepared
message bytes, including native LF termination and, on conflicts,
the comment-prefix ` Conflicts:` line and comment-prefix/tab path
lines with native path quoting and blank-line placement.

**REQ-merge-state-merge-autostash** (wire): MERGE_AUTOSTASH MUST name the saved
stash commit through the worktree reference view, encoded as a full-id
line in the files layout.

**REQ-merge-state-auto-merge** (wire): AUTO_MERGE MUST be a reference to the
ort result tree in the worktree's view, encoded by that reference
layout, including a full-id line for files.

**REQ-merge-state-squash-message** (wire): `SQUASH_MSG` MUST begin with
`Squashed commit of the following:\n` followed, for each squashed commit
in walk order, by `\ncommit <full-commit-id>\n`, an optional
`Merge: <short-parent-1> <short-parent-2>...\n` line (using abbreviated
hexadecimal parent ids at the supplied object-id abbreviation width when
the commit has at least two parents), `Author: <name> <<email>>\n`,
`Date:   <author-date>\n` (three spaces after `Date:`, formatted in the C
locale as `<Dow> <Mon> <D> <HH:MM:SS> <YYYY> <±HHMM>` in the author's
recorded UTC offset), and — when the commit message contains at least one
non-blank line after skipping leading and trailing blank lines — an empty
line (`\n`) followed by each remaining message line with trailing ASCII
whitespace (`SP`, `HT`, `LF`, `VT`, `FF`, `CR`) stripped, indented by four ASCII spaces (including
`"    \n"` for interior blank lines) and terminated by LF, omitting that
post-header empty line when the commit message is empty or all-blank, and
never creating `MERGE_HEAD` for squash.

**REQ-merge-state-step-heads** (wire): CHERRY_PICK_HEAD, REVERT_HEAD and
REBASE_HEAD MUST name the current source commit through the reference
view, using full-id lines in files, with presence governed by the
native transition rather than inferred solely from index conflicts.

**REQ-merge-state-merge-stop** (behavior): A stopped non-squash merge MUST
leave MERGE_HEAD, MERGE_MODE and MERGE_MSG after files and index have
been installed, with ORIG_HEAD naming the original HEAD and
AUTO_MERGE naming the ort result where ort wrote one.

**REQ-merge-state-merge-write-order** (behavior): Native merge projection MUST
follow git's order of installed files and index, then MERGE_HEAD,
MERGE_MODE and MERGE_MSG.

**REQ-merge-state-merge-conclude** (behavior): A successful merge commit MUST
withdraw MERGE_HEAD, MERGE_MSG, MERGE_MODE and AUTO_MERGE after the
commit's reference and base changes are durable, retaining ORIG_HEAD.

**REQ-merge-state-merge-abort** (behavior): Merge abort MUST restore through
the worktree abandonment contract before removing those merge files,
applying MERGE_AUTOSTASH when present rather than discarding its work.

**REQ-merge-state-merge-quit** (behavior): Merge quit MUST remove merge state
and AUTO_MERGE without restoring files or index, saving an outstanding
MERGE_AUTOSTASH to stash storage before deleting its reference.

> A content-conflict example has MERGE_MODE empty and MERGE_MSG
> `Merge branch 'side'\n\n# Conflicts:\n#\tf\n`. The higher-stage
> entries are in index; marker bytes are in the file and AUTO_MERGE's
> tree. No state-file parser treats marker text as conflict authority.

## Stash application projection

**REQ-merge-state-stash-projection** (invariant): Stash application MUST create
no MERGE_HEAD, CHERRY_PICK_HEAD, REVERT_HEAD or sequencer directory,
leaving conflicts in index stages and files, preserving independently
owned native state except the recorded AUTO_MERGE replacement, and
publishing AUTO_MERGE when ort produces it, with switch restoration
subsequently clearing that projection under its switch cleanup rule.

**REQ-merge-state-stash-detection** (behavior): A stash application MUST be
tracked only in memory (or in an in-memory operation-state store), never
persisted as a proprietary sidecar file in `.git/` or inferred from an
unmerged index, AUTO_MERGE, MERGE_RR or CHECKOUT_AUTOSTASH_HEAD alone.

**REQ-merge-state-stash-rerere** (behavior): Selected rerere projection MUST
retain its supplied native MERGE_RR bytes through recorded file
transitions, omitting a stash-owned MERGE_RR when no recorder produced
one and preserving an independently owned record, except switch's
subsequent branch-state cleanup.

**REQ-merge-state-switch-autostash-cleanup** (behavior): After stash application
and its retained-stack save or clean completion, switch MUST move HEAD
to the target, then remove AUTO_MERGE and MERGE_RR as native
branch-state cleanup does, preserving rerere's rr-cache effects and any
unmerged index, with every reference, file and frame-identity change
recorded
before execution and no ready switch stop exposed before cleanup.

**REQ-merge-state-switch-autostash-ref** (wire): Switch's transient saved stash
MUST occupy CHECKOUT_AUTOSTASH_HEAD in the worktree's reference view,
an ordinary private root reference encoded by its reference layout,
installed before cleaning and removed after application or stack save.

**REQ-merge-state-switch-autostash-history** (wire): A switch autostash retained
on the stack after conflict MUST use
`autostash while switching to 'B'` as its history message, where B is
the supplied destination spelling, preserving the stash before the
transient reference is withdrawn.

**REQ-merge-state-stash-guarantee** (invariant, refines
REQ-merge-worktree-stash-guarantees): Stash projection and withdrawal MUST apply
the worktree guarantees to native-file, transient-reference, stack-save
and switch HEAD transitions, with the preparation/installation
boundary defined by REQ-merge-worktree-switch-autostash-guarantee.

> Native Git's switch creates CHECKOUT_AUTOSTASH_HEAD only on its
> three-way merge fallback. Conflicted restoration saves refs/stash and removes
> that transient root; a clean restoration removes it without saving.
> Native status sees unmerged files, not a stash operation in progress.
> MERGE_RR is rerere's output, not a substitute operation identity.
> Switch applies the autostash before updating HEAD to the target, and its
> post-switch branch-state cleanup removes AUTO_MERGE and MERGE_RR even on a
> conflicted restoration. The conflict and rr-cache survive, with HEAD naming
> the target.

## Rebase merge backend

**REQ-merge-state-rebase-basic** (wire): rebase-merge MUST encode head-name as
the full branch name plus LF, or `detached HEAD` plus LF, onto and
orig-head as full-id lines, and interactive as an empty marker for
every merge-backend rebase, even without an interactive request.

**REQ-merge-state-rebase-todo** (wire): `git-rebase-todo` and `done` MUST use
[sequence.md](sequence.md)'s todo wire encoding, with `done` holding
consumed lines in order and `git-rebase-todo` the remaining lines;
`git-rebase-todo.backup` holds the initial serialized todo plan without
interactive editor `#` help-comment prose.

**REQ-merge-state-rebase-counts** (wire): `msgnum` and `end` MUST contain
positive ASCII decimal counts followed by LF, where `msgnum` records the
running count of consumed instructions (initialized from every line moved into
`done` by initial fast-forward pick skipping or from the non-comment command
count of `done` when repopulated on resume, and incremented by one before each
subsequently executed non-comment todo instruction) and `end` records the
total non-comment command count across `done` and `git-rebase-todo` when the
todo list is populated, without clamping `msgnum` to at most `end`.

> With three initially reused picks followed by break, git writes the
> picks and break to done, makes one start history entry, and leaves
> msgnum `5\n` and end `4\n`. The counts are native cursor bookkeeping,
> not a normalized fraction of completed instructions.

**REQ-merge-state-rebase-message** (wire): message, message-squash and
message-fixup MUST contain exact prepared message bytes under the
sequence's message rules, including each message's final-LF fact.

**REQ-merge-state-author-script** (wire): author-script MUST contain the three
LF-terminated assignments `GIT_AUTHOR_NAME`, `GIT_AUTHOR_EMAIL` and
`GIT_AUTHOR_DATE` in that order, each value enclosed in single quotes (`'...'`)
with every embedded apostrophe (`'`) encoded as `'\''`, leaving exclamation
marks (`!`) literal for the sequencer while encoding `!` as `'\!'` for `am`,
using `@<seconds> <zone>` for a sequencer author date and preserving
the mail date text for `am`.

**REQ-merge-state-author-read** (behavior): Reading author-script MUST decode
only those assignments under the owning sequencer or am single-quote
escape grammar as data, rejecting other executable shell syntax as
corrupt without executing it.

> The sequencer writes `GIT_AUTHOR_NAME='A! O'\''Neil'`; am writes
> `GIT_AUTHOR_NAME='A'\!' O'\''Neil'`. Both end the assignment with LF.

**REQ-merge-state-rebase-stop-ids** (wire): amend MUST contain the full id of
the new commit to amend plus LF, while stopped-sha contains the full
original source id plus LF, not the short id printed in diagnostics.

**REQ-merge-state-rebase-patch** (wire): `patch` MUST contain the native unified
parent-to-source diff bytes for the stopped commit using the supplied
typed diff options, not the resolved worktree diff.

**REQ-merge-state-current-fixups** (wire): current-fixups MUST contain
LF-separated `squash <full-id>`, `fixup <full-id>` or
`fixup -c <full-id>` records without a trailing LF, with native -C
represented by the unflagged fixup spelling in this file.

**REQ-merge-state-rewritten** (wire): rewritten-list MUST contain
`<old-full-id> <new-full-id>` and LF per mapping, and
rewritten-pending one old full-id line per not-yet-final mapping.

**REQ-merge-state-rebase-autostash** (wire): autostash and squash-onto MUST
contain full-id lines for the saved stash and synthetic root commit
respectively when those features require them.

**REQ-merge-state-strategy** (wire): `strategy` MUST contain the strategy name
and LF, while `strategy_opts` contains the ordered option arguments separated
by single spaces and terminated by LF, with double quotes (`"..."`) enclosing
every argument and backslash (`\`) escaping embedded double quotes (`"`) and
backslashes (`\`).

**REQ-merge-state-rebase-options** (wire): The selected typed rebase options MUST
have these native on-disk file encodings inside `rebase-merge/`, with
absent files meaning unselected unless a default below says otherwise.

- quiet, verbose, cdate_is_adate, ignore_date, drop_redundant_commits
  and keep_redundant_commits: empty markers.
- reschedule-failed-exec or no-reschedule-failed-exec: empty marker
  for the resolved choice, with the latter written for false.
- allow_rerere_autoupdate: `--rerere-autoupdate\n` or
  `--no-rerere-autoupdate\n` for an explicit choice.
- gpg_sign_opt: `-S` followed by the signing-key bytes and LF.
- signoff: `--signoff\n`.
- trailer: one selected trailer argument per LF-terminated line.

**REQ-merge-state-rebase-dropped** (wire): dropped MUST be an empty marker
recording a failed missing-commits check, accepted and retained on
read, written on that failure and removed after the native corrected
todo check succeeds or the enclosing rebase state is withdrawn.

**REQ-merge-state-no-reapply** (behavior): A writer MUST omit
no-reapply-cherry-picks because native Git resolves that planning
option before replay and writes no such state file; a reader finding
it treats it as an unknown option-bearing operation record.

**REQ-merge-state-update-refs** (wire): update-refs MUST contain records of
three LF-terminated lines, full reference name, before id and after
id, sorted by reference name, with the all-zero after id denoting an
unexecuted placeholder and no file when there are no targets.

**REQ-merge-state-rewritten-refs** (wire): Labels MUST occupy references under
refs/rewritten/ in the selected private view, with refs-to-delete
containing one full reference name and LF for each cleanup entry.

**REQ-merge-state-rebase-start** (behavior): Rebase start MUST populate basic
state, todo and backup, selected option files and any autostash, move
the initial reusable pick prefix to done, and detach at that prefix's
last commit or onto when empty before its first replay, preserving
native ORIG_HEAD and the original onto spelling in the single start
history entry under the worktree's recorded transition protocol.

**REQ-merge-state-rebase-cursor** (behavior): Before executing an instruction,
native projection MUST move its line from todo to done and update
msgnum and end.

**REQ-merge-state-rebase-conflict** (behavior): A conflicted pick MUST leave
REBASE_HEAD, author-script, stopped-sha, patch and message, with
MERGE_MSG and ort's AUTO_MERGE, without inventing CHERRY_PICK_HEAD
or amend when native rebase does not write them.

**REQ-merge-state-rebase-edit** (behavior): An edit stop MUST leave amend
naming the completed new HEAD, plus author-script, stopped-sha,
patch and message for the source commit, with the instruction in done.

**REQ-merge-state-rebase-break** (behavior): A break stop MUST consume break
into done and leave HEAD at the previous tip, without manufacturing
amend, author-script, stopped-sha or patch for the break itself.

**REQ-merge-state-rebase-manual-commit** (behavior): Manual commit and amend
MUST preserve every rebase-merge file byte-for-byte, including amend,
while clearing ordinary commit-owned MERGE_MSG and AUTO_MERGE state
as native commit does.

**REQ-merge-state-rebase-continue** (behavior): Continue MUST consume amend
and the stopped-step files when advancing, update rewritten mappings,
and project the next instruction's files without clearing outer state
merely because a manual commit concluded the stopped application.

**REQ-merge-state-rebase-finish** (behavior): Finish MUST apply recorded final
reference updates and reattachment before deleting refs-to-delete
labels and rebase-merge, preserving native REBASE_HEAD when the native
finish path leaves it and retaining ORIG_HEAD.

**REQ-merge-state-rebase-abort** (behavior): Abort MUST restore the original
branch or detached HEAD and files under abandonment rules, then remove
rebase state and owned rewritten labels and REBASE_HEAD.

## Cherry-pick and revert sequences

**REQ-merge-state-sequencer-basic** (wire): sequencer/head MUST contain the
original full-id line, abort-safety the most recent sequencer-produced
HEAD full-id line or empty bytes for no HEAD, and todo the remaining
`pick <id> <subject>` or `revert <id> <subject>` LF-terminated lines,
including the currently stopped application.

**REQ-merge-state-sequencer-abbrev** (wire): Written `sequencer/todo` ids MUST
use unique lowercase hexadecimal abbreviations starting from the resolved
minimum abbreviation width — defaulting to `7`, or `core.abbrev`'s explicit
width or approximate-object-count automatic width floored at `7`, supplied as
an input — and lengthened as needed for uniqueness up to full hash width;
readers accept resolvable short or full ids.

**REQ-merge-state-sequencer-options** (wire): `sequencer/opts` MUST use
git-config syntax with an `[options]` section and keys `no-commit`, `edit`,
`allow-empty`, `allow-empty-message`, `drop-redundant-commits`,
`keep-redundant-commits`, `signoff`, `record-origin`, `allow-ff`, `mainline`,
`strategy`, `gpg-sign`, repeated `strategy-option`, `allow-rerere-auto` and
`default-msg-cleanup`, emitting `no-commit`, `allow-empty`,
`allow-empty-message`, `drop-redundant-commits`, `keep-redundant-commits`,
`signoff`, `record-origin` and `allow-ff` only when true, `mainline` only when
positive, `strategy` and `gpg-sign` only when explicitly set, `strategy-option`
once per supplied option, and `edit`, `allow-rerere-auto` and
`default-msg-cleanup` only when explicitly specified.

**REQ-merge-state-sequencer-option-values** (wire): Persisted booleans MUST
use native true/false values, including allow-rerere-auto, mainline
decimal and default-msg-cleanup the native verbatim, whitespace,
strip or scissors string, with strings quoted and escaped under
git-config rules.

**REQ-merge-state-sequencer-auxiliary** (behavior): Reading MUST preserve an
existing sequencer/quiet or sequencer/author-script as auxiliary bytes,
without emitting them for ordinary native pick/revert sequences,
whose author is obtained from CHERRY_PICK_HEAD.

**REQ-merge-state-sequencer-start** (behavior): A multi-commit pick or revert
MUST save head, selected opts and todo before applying its first
commit, leaving HEAD attached when it began attached.

**REQ-merge-state-sequencer-stop** (behavior): A stopped application MUST
write MERGE_MSG and the head file selected below,
retain the current line in todo and update abort-safety to the last
committed step, with ort's AUTO_MERGE when produced.

**REQ-merge-state-sequencer-head-choice** (behavior): A committing pick MUST
write CHERRY_PICK_HEAD after a clean or conflicted application, a
no-commit pick omits it, and revert writes REVERT_HEAD on a conflict
or a clean no-commit application, removing transient heads on commit.

**REQ-merge-state-sequencer-single** (behavior): A standalone application MUST
use its head and message files without creating sequencer solely for
that single application, matching native no-commit head-file choices.

**REQ-merge-state-sequencer-commit** (behavior): A commit concluding a pick or
revert MUST clear the current-step head (`CHERRY_PICK_HEAD`, `REVERT_HEAD`),
`AUTO_MERGE` and message files and remove `sequencer` when `sequencer/todo`
exists with at most one line (no bytes after its first LF), retaining
`sequencer` when further lines remain, without clearing a coexisting
`MERGE_HEAD` or an unrelated stale `REVERT_HEAD` on a sequencer pick's own
successful commit.

**REQ-merge-state-sequencer-advance** (behavior): Continue MUST remove the
completed application from todo before the next application and keep
head at the sequence's original tip while advancing abort-safety.

**REQ-merge-state-sequencer-abort** (behavior): Abort MUST check abort-safety
against current HEAD before restoring head, reporting changed state
rather than resetting unrelated history, and clear the enclosing
sequencer and its current-step files on successful abandonment.

## Mailed patches and apply-backend rebase

**REQ-merge-state-am-input** (structural): The am record MUST accept decoded
mail, patch, message and typed option data from its mail-application
caller, without implementing mail ingestion by sourcing stored scripts.

**REQ-merge-state-am-counts** (wire): rebase-apply/next and last MUST be
positive decimal patch numbers followed by LF, with numbered mail
files named by decimal numbers padded to at least four digits.

**REQ-merge-state-am-mail** (wire): Numbered files MUST retain the split mail
bytes, patch the mailinfo patch output, msg its message-body output,
info its Author, Email, Subject and Date lines, and final-commit the
assembled commit message bytes, without normalization on read.

**REQ-merge-state-am-options** (wire): The am option files MUST encode threeway,
quiet, sign, utf8, messageid and selected rerere-autoupdate as `t\n`
or `f\n`; keep as `t\n`, `f\n` or `b\n`; scissors as empty, `t\n`
or `f\n`; quoted-cr as empty, `nowarn\n`, `warn\n` or `strip\n`.

**REQ-merge-state-am-apply-opt** (wire): apply-opt MUST contain git's
single-quoted argument vector with a leading space before each
argument and LF after nonempty output, or empty bytes for no options.

**REQ-merge-state-am-markers** (wire): applying or rebasing MUST be an empty
marker distinguishing am from apply-backend rebase, with dirtyindex
containing `t\n` when native am records an initially dirty index.

**REQ-merge-state-am-identity** (wire): author-script MUST use the author
assignment format above, abort-safety a full-id line or empty bytes,
original-commit a full-id line for replayed source identity, and
rewritten old/new full-id pairs separated by space and terminated by LF.

**REQ-merge-state-am-rebase** (wire): Apply-backend rebase MUST additionally
retain head-name, onto, orig-head, autostash and selected rebase option
files under rebase-apply with their rebase encodings, plus its numbered
mails and am state, without converting it to rebase-merge on read.

**REQ-merge-state-am-start** (behavior): Am start MUST save split mails and
options, applying or rebasing and abort-safety before publishing next
and last, in that order, which allow the am sequence to be continued, with
standalone am first setting ORIG_HEAD to the starting HEAD or deleting
it for unborn HEAD, and am in apply-backend rebase leaving ORIG_HEAD
to the enclosing rebase without an am-owned update.

**REQ-merge-state-am-stop** (behavior): A failed patch application MUST retain
next at that patch with its numbered mail, patch, msg, info,
author-script and final-commit, plus any native patch-merge-index
encoded under the index-file contract for a three-way fallback.

**REQ-merge-state-am-advance** (behavior): After a committed or skipped patch,
am MUST remove author-script, final-commit, original-commit and
REBASE_HEAD, update abort-safety, then increment next, retaining the
numbered mail files until the whole am sequence ends.

**REQ-merge-state-am-end** (behavior): Am completion or successful abandonment
MUST remove rebase-apply only after its reference, index and file
changes are durable, keeping ORIG_HEAD and preserving a failed
autostash restoration as recorded recoverable work.

## Bisection state

**REQ-merge-state-bisect-start** (wire): BISECT_START MUST contain the short
starting branch name and LF, or the starting full detached id and LF.

**REQ-merge-state-bisect-names** (wire): BISECT_NAMES MUST contain the
single-quoted pathspec argument vector with leading spaces as for
apply-opt, followed by LF even for an empty vector.

**REQ-merge-state-bisect-terms** (wire): BISECT_TERMS MUST contain the bad term
and good term on two LF-terminated lines, default `bad\ngood\n`,
remaining absent until native bisection first establishes the terms.

**REQ-merge-state-bisect-log** (wire): BISECT_LOG MUST contain the native
LF-terminated replay commands and comment lines in execution order,
including `git bisect start` with shell-quoted arguments and
`# <term>: [<full-id>] <subject>` before each recorded classification.

**REQ-merge-state-bisect-marks** (wire): BISECT_ANCESTORS_OK MUST be an empty
marker after ancestry validation, BISECT_FIRST_PARENT one LF when
selected, BISECT_EXPECTED_REV a reference to the expected next commit,
and BISECT_RUN the captured bytes of the native run's state report.

**REQ-merge-state-bisect-refs** (wire): Bisection references MUST use the
private view's refs/bisect/<bad-term>, refs/bisect/<good-term>-<id>
and refs/bisect/skip-<id>, with BISECT_HEAD for no-checkout mode and
BISECT_RESET_WHEN_FOUND containing exactly `original\n` or `found\n`
when reset-on-found is selected, with every other value corrupt.

**REQ-merge-state-bisect-transitions** (behavior): Start MUST record its return
position and pathspec before the log, classifications update their
references and append log entries, and next records the expected
commit before checkout or BISECT_HEAD advancement.

**REQ-merge-state-bisect-reset** (behavior): Reset MUST restore the requested
return position before deleting the bisection-owned files and
references, leaving a concurrent merge or sequence record untouched.

## Notes merge projection

**REQ-merge-state-notes-detection** (behavior): State reading MUST detect notes
merge independently after the ordinary merge, rebase, pick, revert,
bisection and sequencer checks, using NOTES_MERGE_REF or
NOTES_MERGE_PARTIAL as evidence, retaining every coexisting kind, and
classifying NOTES_MERGE_PARTIAL or a nonempty NOTES_MERGE_WORKTREE
without NOTES_MERGE_REF as an incomplete notes merge that only its
abandonment may act on and that blocks nothing but the installation of
another notes-merge conflict, never as corrupt state failing the read,
while an empty residual directory alone signals no operation.

> Git leaves exactly that residue: a `notes merge` into a destination
> another worktree is already merging dies after writing the partial
> commit and the worktree files but before `NOTES_MERGE_REF` (writing
> `NOTES_MERGE_WORKTREE` and `NOTES_MERGE_PARTIAL` before checking
> destination contention); notes-merge abandonment clears it.

**REQ-merge-state-notes-ref** (wire): NOTES_MERGE_REF MUST be a symbolic
reference in the selected worktree view to the destination notes
reference, encoded in the files layout as `ref: `, its full name and
LF, never as a copy of its resolved commit id.

**REQ-merge-state-notes-partial** (wire): NOTES_MERGE_PARTIAL MUST name the
partial merge commit through the selected reference view, encoded as
a full-id line in the files layout, with local then remote parents
and a tree containing merged nonconflicting notes and no entry for
any conflicted annotated object, not even its local note.

**REQ-merge-state-notes-message** (wire): The partial commit's message MUST
contain `Merged notes from R into L`, with full remote and local
reference spellings, followed when note conflicts exist by
`\n\nConflicts:\n` and one tab,
lowercase full annotated-object id and LF per note conflict in
ascending object-id order, with no additional final LF.

**REQ-merge-state-notes-files** (wire): Each note conflict MUST occupy a
regular file NOTES_MERGE_WORKTREE/<full-annotated-object-id> without
fanout, holding the content merge's exact result for two present
sides with full local and remote reference names as marker labels
and no base label, or the surviving note verbatim for modify/delete,
using the selected content presentation, default seven-character
merge markers and LF for LF inputs.

**REQ-merge-state-notes-install** (behavior): Notes projection MUST install
NOTES_MERGE_WORKTREE and its conflict files, then NOTES_MERGE_PARTIAL,
then NOTES_MERGE_REF,
inside its already durable installing transition, with ready exposed
only after all three projection components are durable.

**REQ-merge-state-notes-data** (behavior): A native ready notes merge MUST
derive its local and remote commits and message from the partial
commit, its destination from NOTES_MERGE_REF, manual strategy from
the stopped native form, its base from the ordered merge bases of
those parents, and original conflict sides from their notes trees,
keeping current resolution files separate from original conflict data.

**REQ-merge-state-notes-resolutions** (behavior): Notes-merge conclusion MUST
read regular resolution files named by full annotated-object ids
into blobs and add them to the partial tree, treating a removed
conflict file as deletion and an empty file as an empty note, ignoring
non-id filenames and accepting marker text literally without a
marker-based unresolved check, retaining file-tree confinement.

**REQ-merge-state-notes-conclude** (behavior): Notes conclusion MUST reuse
the partial commit's exact message and ordered parents with supplied
concluding identity and time, move the destination using the partial
commit's first parent as its expected old value, and use `notes: `
plus the partial message's trimmed subject as history text, retaining
the operation on a failed expectation rather than overwriting a
concurrent notes edit.

**REQ-merge-state-notes-cleanup** (behavior): Successful conclusion or abort
MUST delete NOTES_MERGE_PARTIAL and the symbolic NOTES_MERGE_REF
itself without following it, then remove all contents of
NOTES_MERGE_WORKTREE while retaining its empty top-level directory.

**REQ-merge-state-notes-nonnotes** (wire): For unresolved non-note path
conflicts in a notes tree merge, the tentative entry in the partial
commit's tree (`NOTES_MERGE_PARTIAL`) MUST be the local side's entry,
or its absence where the local side has none, so that native notes-merge
conclusion publishes what git's own merge would have kept.

**REQ-merge-state-notes-interop** (wire, refines REQ-merge-state-roundtrip): For matching
admitted notes histories, resolved content options, identities and
times, the notes conflict projection and native completion MUST be
byte-identical to native Git, retaining the notes domain's explicitly
different non-note path merge and inherited admission differences.

> Conflicting local "ours\n" and remote "theirs\n" notes
> render `<<<<<<< refs/notes/commits\nours\n=======\ntheirs\n`
> followed by `>>>>>>> refs/notes/side\n`. The partial tree lacks the
> annotated id; its message retains the Conflicts: section after
> conclusion, but the reference history records only the merge subject.
> Both conclusion and abandonment leave an empty NOTES_MERGE_WORKTREE.
> Native notes-merge conclusion accepts unchanged marker files and fails
> its update when the destination no longer equals the partial's first
> parent.

## Operation state and recovery coordination

In-progress worktree operations (`merge`, `rebase`, `cherry-pick`,
`revert`, `am`, `bisect`, `notes merge`) are represented on disk
exclusively through native Git's state files (`MERGE_HEAD`,
`MERGE_MSG`, `MERGE_MODE`, `AUTO_MERGE`, `ORIG_HEAD`, `CHERRY_PICK_HEAD`,
`REVERT_HEAD`, `REBASE_HEAD`, `.git/rebase-merge/`, `.git/rebase-apply/`,
`.git/sequencer/`, `BISECT_START`, `NOTES_MERGE_PARTIAL`,
`NOTES_MERGE_REF`), never through a proprietary sidecar operation file.

**REQ-merge-state-private-transition** (behavior): During a multi-step worktree
operation transition, the in-process operation state (or in-memory
operation-state store) MUST track step progress, touched-path
before/after images, reference expectations and whether a `rerere`
recorder has run, while on-disk persistence in a directory repository
uses only Git's native state files so continuation, abandonment and quit
interoperate directly with native Git.

**REQ-merge-state-native-completion** (behavior): Reading operation state MUST
detect active operations from their native Git detection files and
directories (`MERGE_HEAD`, `rebase-merge/`, `rebase-apply/`, `sequencer/`,
`CHERRY_PICK_HEAD`, `REVERT_HEAD`, `BISECT_START`, `NOTES_MERGE_REF`).

**REQ-merge-state-native-progress** (behavior): Native edits or advancement at
a ready boundary MUST supply current operation data from the native Git
state files (`rebase-merge/done`, `rebase-merge/msgnum`,
`rebase-merge/git-rebase-todo`, `sequencer/todo`, `rebase-apply/next`,
`rebase-merge/stopped-sha`).

## Exclusion and durability

**REQ-merge-state-operation-lock** (wire, refines REQ-merge-worktree-exclusion): Worktree
operation exclusion MUST use standard Git lockfiles (`index.lock`,
`HEAD.lock`, `git-rebase-todo.lock`, `update-refs.lock`) created by
exclusive file creation (`O_CREAT|O_EXCL`), never writing a proprietary
operation lockfile.

**REQ-merge-state-lock-bound** (behavior): Lock acquisition MUST consume the
caller-supplied finite wait bound and report lock held with the
obstructing path on expiry, retaining the filesystem's rule that only
the caller can remove a lock left by a dead process.

**REQ-merge-state-lock-order** (invariant, refines REQ-worktree-directory-hold-order): The
directory lock order MUST acquire `index.lock` and native operation
`.lock` files in deterministic order without reacquiring an already held
lock.

**REQ-merge-state-index-lock** (invariant): Installing files and index MUST
hold `index.lock` from the checked snapshot through index replacement.

**REQ-merge-state-native-publish** (behavior): Each native state file MUST be
published whole by temporary-file write, sync and atomic rename, taking
native per-file `.lock` files where git takes them (`git-rebase-todo.lock`
and `update-refs.lock`), with all changed directory entries durable
before returning ready.

**REQ-merge-state-coherent-read** (behavior): Operation-state reads MUST read the
native state files and directories consistently according to Git's
precedence rules.

**REQ-merge-state-clear-order** (behavior): Concluding or aborting an operation
MUST make final files, index and reference changes durable, then remove
the native state files and directories belonging to the concluded
operation and sync their parent directories.

## Endings and conformance

**REQ-merge-state-guarantees** (invariant, refines REQ-operations-guarantee-named):
Each state-file replacement MUST be atomic over its file.

**REQ-merge-state-projection-guarantee** (invariant, refines
REQ-operations-guarantee-named): Native state-file installation and withdrawal MUST be
recoverable over their file and reference sets through the native
record, with explicit completion available.

**REQ-merge-state-outcomes** (behavior): A state-file operation MUST end in its
decoded value or completed replacement, unknown operation in progress,
corrupt, recovery state changed, not registered, lock held, storage
failure, native progress beyond recovery, cancelled, or an error of
the file tree, reference, index or object operation it required, only
with that kind's cause present.

**REQ-merge-state-error-data** (behavior): Failure MUST carry the affected
file, offset or field when known, detected operation and phase,
completed publications and any unknown durability, retaining original
dependency data and leaving unrecognized operation state untouched.

**REQ-merge-state-precedence** (behavior): State-file operations MUST apply the
worktree's registration and already-cancelled rules before storage
access, then decode and check state before any replacement, preserving
file-tree path and capability precedence when invoking that part.

**REQ-merge-state-live** (behavior): A state-file operation MUST succeed when its
record is supported and decodes, expected states match, required locks
are obtained within the bound, storage and dependencies succeed and
cancellation remains unraised.

**REQ-merge-state-cancel** (behavior): Cancellation MUST obey atomic publication
after rename and otherwise leave completed native state-file projection
steps durable, removing only owned temporary and lock
files before returning.

**REQ-merge-state-byte-identity** (wire): Native projection at an equivalent
merge, rebase or cherry-pick conflict stop MUST equal native Git's
operation-file names and bytes for identical input history,
options, hash format, abbreviations, labels, locale, identities, dates,
mail parsing and caller-supplied messages.

**REQ-merge-state-roundtrip** (behavior): Supported native state files MUST remain
continuable and abandonable across library and native entry points at
ready boundaries, subject to inherited admission differences, with
in-memory stash-application state offering in-process recovery and
abandonment because native git has no corresponding on-disk operation
record or command.

> Oracle: list and byte-dump all changed administrative files at each
> stop; compare native worktree status, staged index entries and
> reference values separately. Stat-dependent index bytes are governed
> by index-file.md, not operation-file identity. Direct state-file tests cover
> transitions that are not externally stoppable, such as todo moving
> before execution. Unsupported or damaged state is preserved rather
> than deleted.
