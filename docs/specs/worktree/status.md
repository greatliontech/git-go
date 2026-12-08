# Status

Status in Tier 1 `worktree` answers what a worktree holds against what its
index proposes and what `HEAD` (or an explicit baseline tree) records: the
changes staged, the changes not staged, and the paths the index does not know.
It is two comparisons and a scan over narrow workspace, `index`,
object-reader, ignore, conversion, optional watcher/`FSMonitor` dirty-path
hint, and optional `0160000` gitlink submodule callback inputs — each input
explicit, each answer data, zero `.gitconfig`, `.gitmodules`, or `os/exec`
dependencies, and it writes nothing. This document defines status: its
plain-value inputs, the parts of its answer, how a file is compared with its
entry, the classification of paths the index does not record, conflicted
paths, rename detection, limiting by pathspec, dirty-path hint soundness and
early stopping, and what it never does.

The contract has the four parts of the store specifications: what
success means; the errors an operation can end in, each allowed only
when its cause is present; when success is owed; and the errors owed
ahead of the others.

## Terminology

**status** (term): the operation given a worktree's index snapshot, its
`HEAD` commit's tree (or no tree when `HEAD` is unborn), its file tree, the rule set that applies, the
conversions that apply, and status options, that yields staged changes,
unstaged changes and unrecorded paths as a stream.

**stage-0 tree** (term): the tree path tree building in the object
builders specification makes from an index's entries with stage number
0 that do not carry intent to add,
leaving out every conflicted path; it exists for every index, where the
index tree exists only for one without conflicts.

**staged change** (term): a tree difference between the `HEAD`
tree, with the conflicted paths left out of it, and the stage-0 tree, as
tree comparison defines a difference.

**unstaged change** (term): a path whose index entry and file differ:
the file's content as it would be stored differs from the entry's id;
the file's kind or, where the file tree holds them, executable bit
differs from the entry's mode; the file is absent, a deletion; or the
entry carries intent to add and the file is present, an addition
whatever the file holds.

**unrecorded path** (term): a path the file tree holds that no index
entry records, classified untracked or ignored by the rule set, or a
nested repository, which is one untracked path.

**status options** (term): plain-value options (whose uninitialized defaults
mean literal off/unset without nullable scalar tri-state pointers, paired with
explicit default option constructors) and optional capability seams choosing how
unrecorded paths are reported (each file, a directory holding only unrecorded
paths as one entry, or not at all); whether ignored paths are reported, and
for a directory not itself ignored that holds only ignored paths, whether the
directory or its paths are reported; whether renames are detected among staged
changes, among unstaged changes, and with what options; a pathspec selector;
an optional dirty-path / `FSMonitor` candidate hint seam; an optional
`0160000` gitlink submodule handler callback; and whether to stop at the first
difference.

## The answer

**REQ-status-options-plain** (structural): Status options MUST use plain
scalar fields and optional capability hooks whose uninitialized defaults mean
literal off/unset without nullable scalar tri-state pointers or `git config`
key lookups — where uninitialized options disable unrecorded-path reporting
(`no`), ignored-path reporting (`no`), and rename detection, while explicit
default option constructors select directory-collapsed untracked reporting
(`normal`) with ignored-path reporting and rename detection off.

**REQ-status-direct-entries** (structural): Staged comparison MUST accept entry
views of the baseline and candidate without encoding or publishing either
as an object tree merely to compare them.

**REQ-status-parts** (behavior): A status that succeeds MUST yield the
staged changes, the unstaged changes and the unrecorded paths its
options ask for, each as data, together with
each conflicted path with its stage numbers, and for each `0160000` gitlink
submodule entry any commit relation and change flags returned by the optional
submodule handler seam (`REQ-status-submodule-seam` and
`REQ-status-submodule`), unless REQ-status-stop-first ends it earlier.

**REQ-status-staged** (behavior): Staged changes MUST be the tree
comparison of the `HEAD` commit's tree with its conflicted paths left
out, or no tree where `HEAD` is unborn, with the stage-0
tree, limited by the pathspec given, with rename detection applied
when the options ask for it, so that a conflicted path is on neither
side.

**REQ-status-unstaged** (behavior): The unstaged changes MUST be, for each
index entry within the pathspec that is not conflicted, the entry whose
file differs from it under the unstaged change term, reported with the
difference's kind, with rename detection among them when the options
ask for it.

**REQ-status-conflicted** (behavior): A conflicted path MUST be reported as
such, with its stage numbers, modes and ids, and not as a staged or
unstaged change.

**REQ-status-unrecorded** (behavior): The unrecorded paths MUST be every
path the file tree holds, within the pathspec, that no index entry
records, each classified ignored when the rule set ignores it or an
ancestor of it, and untracked otherwise, reported as the options ask.

**REQ-status-nested** (behavior): A nested repository, as the index
changes specification defines one, MUST be reported as one untracked
path and never descended into.

**REQ-status-empty-directory** (behavior): A directory holding no file,
directly or beneath, MUST NOT be reported.

**REQ-status-untracked-directory** (behavior): When the options collapse
directories, a directory holding no recorded path and at least one
untracked path MUST be reported as one untracked entry, whatever
ignored paths it also holds, one holding a recorded path being
descended into.

**REQ-status-ignored-directory** (behavior): A directory the rule set does
not ignore that holds only ignored paths MUST be reported, when ignored
paths are asked for, as one ignored entry or as its paths, as the
options choose, and not at all otherwise.

> Git's `status --porcelain=v2` renders exactly this: staged and
> unstaged changes per path, an intent-to-add entry as an unstaged
> addition, conflicted paths with their stages, untracked and ignored
> paths with the `traditional` or `matching` choice for a directory of
> ignored files, a nested repository as one untracked directory,
> renames with a score. Rendering is a separate step; the answer here is
> data, which a caller that asks only "is it clean?" can stop at the
> first item of. Staged changes are computed by comparing the worktree's
> current `HEAD` tree against the index.

## Comparing a file with its entry

**REQ-status-compare** (behavior, refines REQ-content-filter-apply-status): A file MUST
be compared with its entry by converting its bytes as the selected inbound
pipeline would store them and comparing the result with recorded content,
unless evidence establishes the same comparison result for every dependency
or an explicitly selected native assumption policy permits skipping it.

**REQ-status-compare-no-write** (invariant): The conversion for a
comparison MUST produce the bytes as they would be stored without
storing anything and without any other side effect of the inbound
conversion the library performs.

**REQ-status-kind** (behavior): A file whose kind differs from its entry's
mode, or whose executable bit differs where the file tree holds them,
MUST be an unstaged change whether or not its content matches; on a
file tree that holds no symbolic links, a symbolic link entry's file is
a regular file compared by its content against the link's target, and
on one that holds no executable bits the bit is not compared.

**REQ-status-assume-unchanged** (behavior): Under the selected Git flag policy,
an entry carrying assume unchanged or skip MUST be classified as unchanged
without reading its file, retaining assumed/skipped provenance rather than
reporting verified equality; verification requests compare the entry or
report that its excluded content has not been verified.

**REQ-status-submodule-seam** (structural): Status options MUST expose a
narrow optional submodule handler callback seam for `0160000` (gitlink)
entries so callers such as Tier 3 `porcelain/submodule` or GUI controllers can
inspect submodules in-band without `worktree` importing `.gitmodules`,
submodule configuration or `os/exec`:

- When a submodule handler is supplied, status invokes it in-band for each
  non-conflicted `0160000` gitlink entry within the active pathspec (passing
  cancellation, the entry path, and the recorded commit id) and reports the
  returned commit relation and change flags (or omits the entry when the
  handler answers `ignore=all`).
- When no submodule handler is supplied (the uninitialized default), status
  still reports staged `0160000` gitlink differences (`HEAD` tree versus
  stage-0 index) under REQ-status-staged and conflicted gitlink stages under
  REQ-status-conflicted, without opening nested subrepositories or parsing
  `.gitmodules`.

**REQ-status-submodule** (behavior): An entry whose mode is `0160000`
(gitlink) MUST be evaluated in the working tree exclusively through any
supplied submodule handler (`REQ-status-submodule-seam`) — reporting its
commit relation and change flags, or nothing at all when the handler answers
`ignore=all`, without comparing it as regular-file or directory content or
descending into it as unrecorded paths.

> A fingerprint can avoid reading content under its selected evidence or
> native assumption policy; otherwise content is compared as it would be stored, which
> is where the content filters plug in. Without that, every file in a
> repository with line-ending conversion would look modified. An
> external filter program does whatever the program does; the library
> itself writes nothing. Git compares a symbolic link's file as content
> where the filesystem has no links, and skips the executable bit where
> it has none; both are followed here.

## Change notices and early stopping

**REQ-status-fsmonitor-seam** (structural): Status options MUST accept an
optional dirty-path / `FSMonitor` candidate hint seam supplying either a valid
candidate-dirty path set (workspace-relative file paths and directory prefixes
observed as potentially modified since the index snapshot's baseline) or an
invalidated/unavailable state, without Tier 1 `worktree` importing `os/exec`,
`host` or `.gitconfig`, so IDE/GUI native filesystem watchers (`inotify`,
`FSEvents`, `ReadDirectoryChangesW`) and Tier 3 `host` `fsmonitor` adapters
plug in directly.

**REQ-status-fsmonitor-soundness** (behavior): When a valid candidate-dirty
hint set is supplied, status MUST stat-probe or read only candidate-dirty
paths and their invalidated index and untracked-cache neighborhoods —
specifically tracked index entries matching a candidate path, lying beneath a
candidate directory prefix (including case-folded directory matches on
case-insensitive workspaces), or lacking an established clean stat/monitor
baseline fingerprint (newly staged, racy-timestamp, `FSMN`-dirty or
`intent-to-add` entries), together with workspace directories invalidated by
candidate paths or lacking valid untracked-cache coverage for the active
ignore/attribute state — reusing established clean classifications elsewhere,
falling back automatically to a full workspace scan when the hint seam is
absent or reports invalidation, token mismatch or watcher resync, and yielding
the exact same staged, unstaged, conflicted, untracked and ignored answers as a
full scan whenever the hint set contains every workspace path created,
modified, renamed or removed since the baseline.

**REQ-status-change-notice** (behavior): Incremental status MUST yield the same
classifications and evidence dispositions as a fresh scan under the selected
policy, reusing only previously observed paths whose content continuity,
baseline and candidate inputs, rules, attributes, conversion pipeline,
recorded-content context, provider/context identities, options and selection
remain established unchanged; changed dependencies invalidate affected paths,
and unknown dependency coverage or notice continuity requires a fresh scan.

**REQ-status-stop-first** (behavior): A status asked to stop at the first
difference MUST end successfully once it has yielded one staged
change, unstaged change, conflicted path, or untracked path where the
options report untracked paths, reporting that it
stopped early.

> Reuse needs those inputs and prior coverage; the
> earlier answer is the caller's to keep, since status writes nothing.
> Stopping at the first difference answers "is it clean?" as an empty
> `git status --porcelain` does: ignored paths do not count.

## What status never does

**REQ-status-no-write** (invariant, refines REQ-worktree-reads): A status MUST
change no file, no index entry, no fingerprint and no
operation state.

**REQ-status-no-refresh** (structural): Recording fresh fingerprints for
the files a status found matching MUST be a separate operation the
caller asks for, as the index specification defines refreshing.

> Plain `git status` rewrites the index, refreshing cached file
> information as it goes; `git --no-optional-locks status` does not.
> Here status never writes and refreshing is explicit; git's refresh is
> an optimisation, and skipping it costs time, never correctness. A
> listed divergence.

## How an operation ends

**REQ-status-outcomes** (behavior): A status that ends MUST end in success
or in failure with an error of one of these kinds: invalid pathspec,
invalid comparison options, attribute rules unavailable, program
refused, a kind the filters specification names, a kind a caller-supplied
dirty-path hint or submodule handler callback returns, a kind the file tree
names, a kind the object source names, corrupt, storage failure,
cancelled.

**REQ-status-truthful** (invariant): A status MUST NOT fail with an error
of any of those kinds unless the cause, or the condition for reporting
it, that the term defining the kind states was present.

**REQ-status-partial** (invariant): A status that fails after yielding
part of its answer MUST NOT later yield more or report success.

**REQ-status-options-first** (behavior): A status given an invalid pathspec
or invalid comparison options MUST fail with that error before reading
anything, whether or not its cancellation signal is raised.

**REQ-status-cancel** (behavior): A status that REQ-status-options-first does
not fail, asked while its cancellation signal is raised, MUST fail with
the cancelled error before reading the file tree or the index.

**REQ-status-live** (behavior): A status asked with valid options while
its cancellation signal is not raised MUST succeed when the index and
any `HEAD` tree decode, the file tree's reads and listings succeed, the
rule set and the conversions answer for every path, the objects it
reads decode, and the signal is not raised before it ends.

## Interoperation

**REQ-status-native** (behavior): A status selecting the Git stat-cache and flag
policies and rendered as `git
--no-optional-locks status --porcelain=v2` renders it MUST equal the pinned
Git oracle's output for the same worktree, index, rules, conversions and
options, where the index
carries no fingerprint git's refresh would change.

> Fingerprints are the one input git's status
> changes as it runs; comparing after an explicit refresh removes that
> difference.

## Concurrency

**REQ-status-concurrent** (invariant): A status running while other
operations change the worktree MUST report each path as it was at some
moment during the status, or as changed where the file was being
rewritten in place as it was read, and never an answer that mixes one
index snapshot's entries with another's.
