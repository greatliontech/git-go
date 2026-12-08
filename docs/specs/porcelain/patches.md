# Applying patches and mailed changes

This specification covers two distinct architectural layers:

- **Tier 1 `diff/patch` (destination-free patch application) & Tier 1 target
  installation (`object`, `worktree`):** pure 2-way and 3-way unified, Git
  extended, and binary (`literal` and `delta`) [patch](../trees/patches.md)
  application in `diff/patch` over in-memory byte buffers, tree objects,
  and abstract content-source / narrow entry-source seams (with zero
  imports of `lib/filetree`, `index`, `worktree`, or `porcelain/*`), accepting
  an optional narrow 3-way text-merge callback hook (such as Tier 1
  `merge/text`) and returning an immutable application report before any
  destination is changed; index-snapshot and workspace content-source
  adapters plus snapshot-bound target installation into tree objects (`object`),
  `index`, and workspace targets (`worktree`, backed on disk by Tier 2
  `stores/worktree/fs` over `lib/filetree`, with optional `rerere` recorder
  callback) compose in Tier 1 on top of `diff/patch`.
- **Tier 3 `porcelain/patchmail` (RFC 2822 / `mbox` / `format-patch` / `am`
  mail workflows):** patch-mail generation (`format-patch`), mailbox splitting
  and foreign-format conversion (`mbox`, `mboxrd`, `stgit`, `stgit-series`,
  `hg` / `mailsplit` + `mailinfo`), and `am` mail-series application composing
  Tier 1 `diff/patch` with [commit preparation](../merge/commit.md) and
  [sequence control](../merge/sequence.md), plus
  [operation state](../merge/worktree.md) and its
  [native files](../merge/state-files.md) for `.git/rebase-apply/` worktrees.

Configuration-key translation (`apply.*`, `core.whitespace`, `format.*`,
`mailinfo.*`, `am.*`) lives in Tier 3 `config/*`. The baseline is the pinned Git oracle.

## Terms

**patch application** (term): computation in Tier 1 `diff/patch` of changed
path content, modes and presence from ordered two-sided patch data and a
supplied byte buffer, tree object or abstract content-source / narrow
entry-source view (which Tier 1 `worktree` adapts over index snapshots
and workspace views), independently of installing that result.

**application report** (term): ordered path and hunk outcomes, resulting
content, modes and presence, offsets, reduced context, whitespace
findings, rejected hunks and any three-way conflicts, bound to the
source snapshot used to compute them, with in-memory objects and unresolved
merge results retained when needed rather than implying all conflicts have a
concrete or settled result.

**invalid apply options** (term): the error kind caused by an unknown
target or matching mode, negative strip or context count, unsafe-paths
override request, or incompatible three-way and reject choices.

**patch not applicable** (term): the error kind caused by failed
preimage or index/file agreement, an unavailable or ambiguous required
base identity, hunk mismatch, binary verification failure, missing
applicable content, forbidden whitespace errors or a path operation
whose required source or destination state does not hold, or disagreement
with an explicitly required expected postimage.

**empty patch refused** (term): the error kind caused by application
input containing no patch when allow-empty is not selected.

**invalid mail options** (term): the error kind caused by an unknown
mail format or option mode, invalid numbering or filename settings,
missing required mail-generation or series-source values, or a
stgit-series request with other than one series source.

**malformed patch mail** (term): the error kind caused by mail bytes
that the selected splitter, foreign-format converter or mailinfo
cannot interpret, failed format detection, or missing author
information needed to make an am commit; its data carries message
ordinal, byte location and cause.

> A refusing applypatch-msg or pre-applypatch ends in commit
> preparation's hook refused, whose data names the role, here with the
> message ordinal beside the original cause and captured output.

**patch mail** (term): one mail's original bytes, decoded author name,
email, date and subject, body, extracted patch bytes, Message-ID when
present, and metadata decoding and source provenance.

**mail application step** (term): an am sequence step holding one
patch mail, its resolved application and commit options and its pending
or completed application, without a separate resume mechanism.

## Application inputs and matching

**REQ-patch-apply-tier-boundary** (structural): Pure destination-free 2-way and
3-way unified, Git extended and binary patch application MUST live in Tier 1
`diff/patch` with zero imports of `lib/filetree`, `index`, `worktree`,
`porcelain/*` (including `porcelain/patchmail` and `porcelain/rerere`), RFC 2822
/ `mbox` mail codecs, `stores/*`, `gitdir`, `config/*`, `rules/*` or `host`,
so callers applying patches to byte buffers or tree-object / content-source
views depend only on pure Tier 1 diff/object primitives while `worktree`
composes `index` and workspace adapters and target installation in Tier 1.

**REQ-patch-apply-byte-buffer** (structural): Tier 1 `diff/patch` MUST support
applying a single-file unified, Git extended or binary patch directly to an
in-memory byte buffer (and mode/presence state) without requiring an
object reader or content source, alongside multi-path application over
tree objects and abstract content-source / narrow entry-source seams
(adapted by Tier 1 `worktree` for index and workspace targets).

**REQ-patch-apply-inputs** (structural, refines REQ-config-core): Application MUST
take patch data, a byte buffer or abstract content/entry source, explicit target
profile and plain-value matching options (whose uninitialized default values mean literal
off/`false`/`0` without nullable tri-state option pointers, paired with
explicit default option constructors), optional narrow attribute and conversion
callbacks, an optional object reader and prefix resolver and 3-way
text-merge callback hook (`REQ-patch-apply-threeway-seam`) for three-way work,
an optional hunk-selection callback (composable with
[index edits](../worktree/index-changes.md) in `worktree`), and cancellation
without reading ambient configuration or requiring a worktree.

**REQ-patch-apply-result** (behavior): Successful computation MUST return an
application report containing every selected path and hunk outcome,
without installing any file, index or reference change.

**REQ-patch-apply-reconstruction** (invariant): Application success MUST describe
the actual supplied target and selected edits, without claiming equality
to the comparison's original new bytes merely because patch data parsed
or rendered; an explicitly required expected postimage is checked against
the computed bytes and mismatch is patch not applicable before installation.

**REQ-patch-apply-shape** (behavior): Application MUST refuse combined patches,
irreversible or text-converted data without applicable preimages,
opaque external renderings and binary notices without payload as patch
not applicable, rather than interpreting omitted bytes as empty edits.

**REQ-patch-apply-options** (structural): Plain-value matching options MUST
offer reverse direction (`false` when uninitialized), strip count (an integer
where `0` means literal `-p0` and explicit default apply option constructors
set `1`), directory prefix (empty when uninitialized), ordered include/exclude
rules, context reduction toggle and minimum retained context (defaulting to
retaining all supplied context without reduction), zero-context permission
(`false` when uninitialized), whitespace matching mode (`exact` when
uninitialized), whitespace action (`nowarn` when uninitialized, with explicit
default apply option constructors setting `warn`), inaccurate-EOF permission
(`false` when uninitialized), reject mode (`false` when uninitialized),
allow-empty permission (`false` when uninitialized), and an optional
hunk-selection function whose absent default selects all hunks and path
changes.

**REQ-patch-apply-hunk-filter** (behavior): A supplied hunk selection MUST run
after path selection and before applicability checks, receive each
selected path's patch and ordered hunks, and return an ordered subset
or split and edited replacements for that path, with explicit choices
for mode, presence, rename and indivisible binary changes, treating an
empty selection as unchanged and applying no unselected header effect.

**REQ-patch-apply-hunk-validation** (behavior): Filtered application MUST
validate returned patch data under the patch grammar and the ordinary
safety, overlap and applicability rules, report malformed patch for
invalid returned data or a changed path identity, and patch not
applicable for an edited hunk that does not apply, preserving original
hunk provenance and leaving destinations unchanged until all selected
changes pass, unless reject mode explicitly requests a partial report.

**REQ-patch-apply-hunk-cancel** (behavior): Hunk selection MUST accept
cancellation without reading a terminal, with a caller's selection
abort ending as cancelled and no automatic whole-patch fallback,
retaining application's finite-input completion and cleanup rules.

**REQ-patch-apply-paths** (behavior): Path translation MUST reproduce native
Git and traditional unified header handling for the supplied strip
count, then prepend directory, preserving rename/copy old and new
roles and `/dev/null` absence without stripping an already-decoded
path a second time.

**REQ-patch-apply-selection** (behavior): Include/exclude selection MUST use
native case-sensitive wildmatch without pathname mode on the new path
or old path for a deletion, with first matching rule deciding and an
unmatched path included only when no include rule exists, after any
explicit path-prefix restriction.

> Apply's include/exclude patterns are not the general pathspec magic
> grammar: `*` can match `/`. The ordered native rule list is a value;
> any separate pathspec preselection precedes it and is explicit.

**REQ-patch-apply-safety** (invariant): Every selected read and write path MUST
remain within its supplied content root and every result path satisfy
checkout's admitted-path and no-write-through-link rules, including
renames, copies and paths rewritten by strip or directory options.

**REQ-patch-apply-unsafe-option** (structural): Patch application options MUST
NOT expose any toggle to bypass path safety (`REQ-patch-apply-safety`).

**REQ-patch-apply-hunk-order** (behavior): Text application MUST process hunks
in patch order against the evolving path image, preserving native
overlap refusal, offset tracking and removal/addition byte order.

**REQ-patch-apply-search** (behavior): Hunk location MUST check the
declared new-start position first followed by expanding nearest-distance
forward then backward offsets, honoring beginning and end anchoring,
target bounds and previously changed-line overlap restrictions.

**REQ-patch-apply-context** (behavior): Context reduction MUST occur only after
the current search fails and a side exceeds the selected minimum,
first relaxing boundary anchors, then removing context from the larger
side or both equally sized sides until the configured minimum is reached,
with every available context line required when fewer than that
minimum were supplied.

**REQ-patch-apply-zero-context** (behavior): Zero-context permission MUST
disable native beginning/end inferences that require context, without
turning unrelated preimage bytes into matching content.

**REQ-patch-apply-whitespace-match** (behavior): Space-change-ignoring and
all-whitespace-ignoring matching modes MUST use git's context-line
whitespace matching and retain target context spelling, independently of
the selected action on newly added lines.

**REQ-patch-apply-whitespace-action** (behavior): Whitespace action modes
(`nowarn` when uninitialized, `warn`, `fix`, `error` and `error-all`) MUST reproduce
git's whitespace decisions using caller-supplied `lib/whitespace` rules and
per-path whitespace rule resolvers (with explicit default apply options
supplying `warn` alongside `trailing-space`, `blank-at-EOF` and
`space-before-tab` checks at tab width eight, and Tier 3 `config/repo`
translating `core.whitespace` and `apply.whitespace` including `strip` as an
alias for `fix`), returning structured whitespace findings as data and applying
byte corrections only for `fix`.

**REQ-patch-apply-whitespace-count** (behavior): Application reports MUST
return all discovered structured whitespace findings and their total
count across selected paths without capping or truncating findings by
action mode.

**REQ-patch-apply-eof** (behavior): Application MUST preserve missing-final-LF
semantics and implement inaccurate-EOF's native paired trailing-LF
workaround only when explicitly enabled.

**REQ-patch-apply-recount** (behavior): The byte-input application composition
MUST offer native hunk-line recounting before strict patch parsing, deriving
hunk counts from body records while retaining original bytes as provenance,
with normalized data then subject to the patch parser's validation.

**REQ-patch-apply-reverse** (behavior): Reversed application MUST exchange side
paths, modes, presence, ids and added/removed records and select the
reverse binary body before checking applicability.

**REQ-patch-apply-path-changes** (behavior): Application MUST implement native
creation, deletion, mode-only changes, rename and copy semantics,
including same-input rename cycles and retained copy sources, without
rerunning similarity detection from the header similarity index.

**REQ-patch-apply-binary** (behavior): Binary application MUST accept literal
and pack-delta bodies, verify the required full old and new blob ids,
delta base length, instruction bounds and result length, and fail as
patch not applicable on any content mismatch after syntax validation.

**REQ-patch-apply-submodules** (behavior): Index-target application MUST require
gitlink ids to match the index and update their ids without touching
submodule repositories, while file-only application checks directory
presence and ignores gitlink commit content as native apply does.

**REQ-patch-apply-empty** (behavior): No-diff input MUST fail as empty patch
refused unless allow-empty is selected, in which case it succeeds
unchanged; a real patch entirely removed by path selection is an unchanged
success independently of allow-empty.

## Three-way application and targets

**REQ-patch-apply-threeway-seam** (structural): Three-way patch application in
Tier 1 `diff/patch` MUST accept an optional narrow 3-way text-merge callback
hook receiving caller execution context (including cancellation), path, base,
ours, and theirs (compatibly satisfied by Tier 1 `merge/text`) together with
object-reader and prefix-resolver blob lookup, without importing `porcelain/*`
or mail codecs, recording the
unresolved `base`, `ours` and `theirs` stage data in the application report
without fabricating `<<<<<<<`/`=======`/`>>>>>>>` marker bytes when a three-way
merge remains conflicted and no conflict-marker rendering callback is opted
into.

**REQ-patch-apply-threeway-input** (behavior): Three-way application MUST
construct the patch's base from recorded old blob identities and its
theirs by applying the patch to those blobs, using current content as
ours in three-way merge analysis, retaining native absent-side and
mode facts without requiring a staging index or worktree.

**REQ-patch-apply-threeway-artifacts** (invariant): Three-way computation MUST
construct any fake-base, proposed-side and concrete result objects in
memory, with no object-store writes until an explicit staging or
installation composition requests them.

**REQ-patch-apply-threeway-materialization** (behavior): An application needing
concrete content from an unresolved three-way merge MUST invoke its explicitly
supplied 3-way content-merge presentation callback (such as `merge/text` under
the content-merge contract), retaining conflict status in the report and
leaving analysis-only unresolved alternatives unencoded when no marker
presentation callback was opted into.

**REQ-patch-apply-threeway-resolution** (behavior): Recorded abbreviated base
ids MUST resolve uniquely to held blobs before three-way use, with
missing or ambiguous base reported as unavailable fallback data and
other required read failures retaining their source error kind.

**REQ-patch-apply-threeway-order** (behavior): The resolved three-way policy
MUST distinguish fallback-after-direct-failure for am from native
apply's three-way-first policy: under three-way-first, (1) a creation,
rename or copy targeting an already-existing destination path not vacated
by another deletion or rename in the patchset is marked direct-to-three-way;
(2) three-way merge is skipped for deletions, gitlink old or new modes,
creations not marked direct-to-three-way, and content-unchanged renames
(zero added and zero deleted lines), and attempted first for remaining
patches (using the empty blob as base for a direct-to-three-way creation);
and (3) whenever three-way merge is skipped or fails (including base
resolution, base patch application, current-content loading or merge
execution failure), direct hunk application runs as fallback unless the
path is marked direct-to-three-way, in which case the path fails without
direct fallback.

**REQ-patch-apply-threeway-conflicts** (behavior): A completed three-way merge
MUST return its clean or conflicted result, side stages and conflict
data, with no implicit conflict-marker installation or claim that a
conflicted result is a clean application.

> Native apply merges content per path; am reconstructs a fake ancestor
> and runs a tree merge. The tree merge contract supplies conflicts and
> resolvers here. Its rename and path behavior governs any result that
> native apply's narrower per-file merge cannot represent identically.

**REQ-patch-apply-index-profile** (behavior): The combined index/files profile
MUST require matching content and mode at every relevant index/file
path before application, even when the patch would apply separately
to both, while cached mode reads and changes only the index target.

**REQ-patch-apply-conversions** (behavior): Stored-form application to regular
worktree files MUST use comparison-only inbound conversion for source
content and outbound conversion on installation, preserving raw
file-only application as a distinct profile for nonrepository use.

**REQ-patch-apply-intent** (behavior): Intent-to-add MUST mark newly created
file-only paths with index intent entries when an index target is
supplied, be ignored under index or cached profiles, and have no
effect when there is no index, matching native option composition.

**REQ-patch-apply-refusal** (invariant): Default application MUST complete all
applicability, whitespace, safety and representability checks before
installing anything, refusing the entire installation when any selected
path fails and carrying the complete discovered failure report.

**REQ-patch-apply-reject** (behavior): Reject mode MUST return applicable
content and failed hunks as a partial-success report, preserving the
failed hunk bytes and reasons without creating `.rej` files, while
invalid options, unsafe paths and dependency failures remain failures.

**REQ-patch-apply-check** (invariant): Check-only application MUST run the same
applicability decisions and return their report without publishing
objects or changing the destination, index, fingerprints or references.

Target installation of a computed `diff/patch` application report into a
tree object (via copy-on-write tree modification and object persistence) or
into `index` and workspace targets (`worktree`, accepting an optional narrow
`rerere` recorder callback) composes in Tier 1 outside the pure `diff/patch`
codec:

**REQ-patch-apply-install-tree** (invariant): Installation as a tree object
MUST build its result tree in memory via copy-on-write tree modification and persist it to the
object store, returning the resulting root id without moving any reference.

**REQ-patch-apply-install-index** (invariant): Index-only installation in Tier 1
`worktree` MUST publish required objects first and replace the index once
atomically, retaining the index-edit snapshot checks, with published objects
separately reported if replacement fails.

**REQ-patch-apply-install-files** (invariant): File installation in Tier 1
`worktree` MUST use checkout's snapshot-bound writer for a memory tree, or its
per-file installation for a worktree directory.

**REQ-patch-apply-install-bare-files** (invariant): File installation into a
directory that is no worktree, having no index, no `HEAD` and no
operation state, MUST execute file by file, its removals first
and then its writes as REQ-checkout-order orders them, each removal and each
path published by rename being one atomic step, bound to the file
fingerprints alone, with the paths removed and installed reported at
every ending.

> Git's `apply` outside a repository writes file by file; here both
> non-repository and worktree file installation proceed over atomic
> per-file renames and removals.

**REQ-patch-apply-install-stale** (behavior): Installation MUST refuse a changed
bound source or destination under checkout's stale-plan or index's
index-replaced rules, without recomputing against new content silently.

**REQ-patch-apply-rerere-input** (structural): Three-way apply into a worktree
MUST accept an explicit optional rerere recorder and its resolved
inputs, with no recorder invocation for computation alone, check-only,
tree-object, cached-index-only or non-worktree directory targets.

**REQ-patch-apply-rerere** (behavior): Conflicted three-way worktree application
MUST invoke the selected recorder after conflict installation,
capturing its index, file and MERGE_RR effects in the installation
transition before publishing them and recording that it ran so
recovery replays saved effects rather than invoking it again, under
REQ-rerere-worktree-guarantee.

**REQ-patch-apply-config** (behavior, refines REQ-config-core): Tier 3
`config/repo` compatibility translation MUST translate `apply.whitespace`,
`apply.ignoreWhitespace` and `core.whitespace` into resolved `diff/patch`
plain-value application options, with explicit options taking precedence and
invalid settings retaining configuration origin data.

## Generating patch mail

**REQ-patch-mail-tier-boundary** (structural): RFC 2822 / RFC 2047 patch-mail
serialization (`format-patch`), mailbox splitting and foreign-format conversion
(`mbox`, `mboxrd`, `stgit`, `stgit-series`, `hg`), `mailinfo` metadata/patch
extraction and `am` mail-series sequence execution MUST reside in Tier 3
`porcelain/patchmail`, composing Tier 1 `diff/patch`, `merge`, `revision` and
`worktree` capabilities rather than coupling `diff/patch` to mail codecs or
sequencer workflows.

**REQ-format-patch-inputs** (structural, refines REQ-config-core): Generation MUST
accept ordered commits or a resolved walk selection, object source,
plain-value patch and mail options (whose uninitialized default values mean literal
off/`false`/`0` without nullable tri-state option pointers, paired with
explicit default option constructors), mail headers, encoding, signature,
numbering, filename, threading, MIME and base information as explicit
values, plus cancellation, with no ambient identity or clock lookup.

**REQ-format-patch-selection** (behavior): Revision composition MUST select
non-merge commits in native format-patch order under the walk contract,
comparing each against its parent or empty tree at a root, omitting
empty changes unless empty-commit emission is explicitly enabled and
using stable patch ids when upstream-duplicate filtering is explicitly
enabled.

**REQ-format-patch-envelope** (wire): Each generated patch mail MUST begin with
`From <full-id> Mon Sep 17 00:00:00 2001` and LF, substituting the
hash-format-width zero id when zero-commit envelope mode is selected and
using native header ordering, folding, LF termination and header/body
separation.

**REQ-format-patch-author** (wire): From and Date headers MUST use the commit
author and original zone in git's mail date form by default, with a
selected replacement sender causing native in-body From preservation
of the original author, including when forced in-body From is selected.

**REQ-format-patch-subject** (wire): Subject generation MUST reproduce native
first-paragraph folding and `[PATCH]` or `[PATCH n/m]` prefixes, offering
numbering modes (`auto` supplied by explicit default options so multiple-patch
series are numbered, explicit `numbered`, explicit `unnumbered` and
subject-preservation), start-number (set to `1` by explicit default options),
custom subject prefix, RFC prefix or suffix and reroll text, including
noninteger reroll values.

**REQ-format-patch-headers** (wire): Ordered To, Cc and additional headers MUST
retain native order, folding and header-reset behavior, controlled by a plain
positive email-header encoding boolean option whose explicit default option
constructor sets `true` for RFC 2047 encoding (`Q` or `B`) of non-ASCII headers
and whose uninitialized `false` default emits raw unencoded headers.

**REQ-format-patch-body** (wire): An inline mail MUST contain native message-body
bytes, an LF-terminated `---` separator, supplied notes when selected,
then [trees/patches.md](../trees/patches.md)'s uncolored patch bytes
under format-patch's defaults, including binary payloads unless binary
payload omission was selected.

**REQ-format-patch-signature** (wire): Signature rendering MUST use the `-- `
delimiter line and caller-supplied signature bytes with native final
blank-line placement, omitting the signature block when the supplied
signature is empty (both the plain uninitialized value and explicit default
format-patch options) rather than embedding any hardcoded Git or library
version string (`format.signature` configuration translation maps
configured signature strings into that typed option, and native-oracle
conformance tests pass the oracle's pinned version explicitly when
comparing default `format-patch` output).

**REQ-format-patch-signoff** (wire): Requested signoff MUST append the supplied
committer's signoff under commit message footer rules without changing
the stored commit or implying that the author supplied that signoff.

**REQ-format-patch-thread** (wire): Threading MUST offer none, shallow and deep
modes using caller-supplied Message-IDs and in-reply-to identity, with native
In-Reply-To and References construction, shallow root preference external
reply then first patch, and deep replies to the previous mail.

**REQ-format-patch-mime** (wire): Attach and inline MIME forms MUST reproduce
native multipart/mixed boundary spelling, preamble, text and patch
part headers, charset, transfer encoding, filename, disposition and
closing boundary for the same supplied boundary value.

**REQ-format-patch-base** (wire): Base information MUST emit native base-commit
and prerequisite-patch-id trailers once on the first patch, with supplied
resolved base and ordered prerequisites and native blank line placement;
automatic base selection is an explicit ancestry and tracking composition,
never implicit repository discovery.

**REQ-format-patch-filenames** (behavior): Generation MUST return native output
names as data (`0001-<sanitized-subject>.patch` under explicit default
options), sanitizing the commit message's first non-blank line before LF (not
the folded first paragraph) by keeping ASCII letters, digits, `.` and `_`,
collapsing any other run of bytes to one `-` between kept bytes, collapsing
consecutive `.` to one, and removing trailing `.` and `-`, with maximum-length
handling (`64` bytes in explicit default options, `0` meaning unbounded),
extension suffix (`.patch` in explicit default options), reroll prefix,
start-number and numbered-files mode.

**REQ-format-patch-output-directory** (behavior, refines REQ-filesystem-publish-rename):
Output-directory selection MUST be a separate file-tree writing
composition over generated filename and byte pairs, each file published
by rename over any existing file, as git's overwrites, under checkout's
admitted-path rule, reporting each completed file in publication order
rather than writing the host current directory from the
renderer.

**REQ-format-patch-native** (wire): Generated patch mails MUST be valid
RFC 2822 / RFC 2047 / MIME / mbox messages that interoperate cleanly with
the pinned Git oracle (`git am` and `git mailinfo`) and this package's own
reader for the same admitted commits, patch options, identities, encoding,
signatures, MIME boundaries, Message-IDs, base trailers and time inputs,
preserving authorship, dates, subjects, bodies, trees and trailers,
subject to the patch compressor fixture and inherited walk and
patch-format qualifications.

**REQ-format-patch-config** (behavior, refines REQ-config-core): Compatibility translation
MUST translate `format.headers`, `format.to`, `format.cc`,
`format.subjectPrefix`, `format.suffix`, `format.numbered`, `format.thread`,
`format.attach`, `format.signature`, `format.signatureFile`,
`format.filenameMaxLength`, `format.from`, `format.forceInBodyFrom`,
`format.encodeEmailHeaders`, `format.notes`, `format.signOff`,
`format.useAutoBase` and `format.outputDirectory` with native precedence
and explicit supplied source contents.

## Reading mail

**REQ-format-patch-read-inputs** (structural): Mail reading MUST accept byte
streams, automatic or explicit mbox, mboxrd, stgit, stgit-series or hg
format selection, source kind and ordered source names, a supplied series
reader and fallback stream when needed, bare-message permission,
CR-preservation choice, subject cleanup policy, scissors option, output
encoding, quoted-CR action and cancellation as explicit values, returning
patch mails rather than host files.

**REQ-format-patch-format-detection** (behavior): Automatic format selection
MUST use the first source alone, defaulting a supplied stream or directory
source to mbox, and otherwise inspect the first nonempty line and the two
lines after it, removing LF and any immediately preceding CR from these
lines and the mail-test rescan lines, then choose the first matching case
below without consuming bytes from the subsequently selected reader.

- Prefix `From ` or `From: ` selects mbox.
- Prefix `# This series applies on GIT commit` selects stgit-series.
- Exact `# HG changeset patch` selects hg.
- A nonempty first line, empty second line and third-line prefix
  `From:`, `Author:` or `Date:` selects stgit.
- Otherwise a nonempty first line selects mbox if rescanning from the
  source start finds, before the first empty line or EOF, only lines
  beginning with space or HT or matching `^[!-9;-~]+:` in C locale.
- No matching case fails as malformed patch mail; mboxrd is explicit.

**REQ-format-patch-foreign-conversion** (wire): Stgit and hg conversion MUST
produce one intermediate mail per supplied source, in source order,
then use the ordinary mailinfo extraction rules, retaining original
source and converted bytes as provenance and treating conversion as
read-only computation rather than writing numbered host files.

**REQ-format-patch-foreign-lines** (wire): Foreign conversion MUST read header
lines by removing LF alone, retaining CR irrespective of CR-preservation
settings, append LF to each emitted header or first body line even when its
input lacked LF, and copy all bytes after that first body line
unchanged, without mbox delimiter splitting or mboxrd unquoting.

**REQ-format-patch-stgit** (wire): Stgit conversion MUST scan until its first
body line, applying these cases in order to each line without LF.

- Discard a line consisting only of git byte whitespace, including an
  empty line; that whitespace is space, HT and CR at this stage.
- Replace the exact prefix `Author:` by `From:`, preserving its suffix.
- Copy a line beginning with `From` or `Date` unchanged.
- Emit the first remaining line as `Subject: ` followed by that line.
- At the next remaining line emit an empty line, then that body line,
  and end header scanning.

> A leading `#` is not a stgit comment rule: absent another matching
> case, it becomes the subject or the first body line.

**REQ-format-patch-stgit-series** (behavior): Stgit-series selection MUST accept
exactly one named series source, discard only lines whose first byte
is `#`, remove LF alone from every other line and resolve each entire
remaining byte string relative to the series source's directory
through the supplied reader, then convert those sources as stgit in
listed order, preserving duplicate entries, whitespace and CR in names.

**REQ-format-patch-series-source** (behavior): Series conversion MUST retain
the supplied reader's path admission and read failures with series
line and source-name data, treating blank lines as empty filenames
rather than comments, and use an explicitly supplied fallback stream
as one stgit source when the list has no noncomment entries, matching
native conversion's empty source-list stream fallback.

**REQ-format-patch-hg** (wire): Hg conversion MUST scan leading lines in order,
convert exact `# User ` prefixes to `From: `, convert `# Date ` under
the date rule below, discard every other line beginning with `# `,
including changeset, Node ID and Parent lines, then emit an empty line
and the first line not matching those cases as the first body line.

**REQ-format-patch-hg-date** (wire): A converted hg Date header MUST equal git's
RFC 2822 rendering of the decimal epoch timestamp and seconds-west
offset, with timezone magnitude
`floor(abs(offset)/3600)*100 + floor((abs(offset)%3600)/60)` and the
opposite sign for a positive west offset, discarding subminute seconds.

**REQ-format-patch-hg-date-parse** (behavior): Hg date parsing MUST skip
optional leading ASCII whitespace before each integer, parse a nonnegative
decimal epoch timestamp (accepting an optional leading `+` and rejecting `-`)
and a signed decimal seconds-west offset (accepting an optional `+` or `-`),
require a literal space immediately after the timestamp digits and no bytes
after the offset digits, and report integer overflow, timezone magnitudes
outside RFC 2822 `±99:59`, local timestamps outside 4-digit Gregorian years
`0001..9999`, or either delimiter failure as malformed patch mail with source,
line and offending date bytes.

**REQ-format-patch-hg-message** (behavior): Hg conversion MUST synthesize no
Subject header, leaving the export's title in the body for ordinary
mailinfo in-body header recognition and am message assembly, whose
whitespace cleanup removes empty leading subject separation.

> Foreign formats ignore CR-preservation during conversion; mailinfo's own
> decoding still applies afterward. Hg's first body line is not
> unconditionally promoted to a Subject field. In-body Subject headers
> remain subject to the ordinary extraction rules.

**REQ-format-patch-split** (wire): Splitting MUST detect standard mbox
`From <sender> <timestamp>` envelope delimiter lines, retain each
envelope line, accept an unseparated message only with bare-message
permission, and retain an entire bare message without splitting body
`From ` lines.

**REQ-format-patch-mboxrd** (wire): Mboxrd decoding MUST remove exactly one `>`
from each line starting with one or more `>` followed by `From `,
after delimiter detection, preserving other bytes.

**REQ-format-patch-cr** (wire): Splitting MUST remove CR immediately before LF
unless CR preservation is enabled, retaining lone CR and incomplete last
lines without conflating this with mailinfo's quoted-CR policy.

**REQ-format-patch-decode** (behavior): Mail extraction MUST perform
RFC 2822 header unfolding, RFC 2047 encoded-word decoding (`Q` and `B`),
RFC 2046 multipart traversal, RFC 2045 `base64` and `quoted-printable`
transfer decoding, and RFC 3676 `format=flowed` unfolding before
message/patch separation, including in-body `From`, `Date` and `Subject`
overrides.

**REQ-format-patch-subject-read** (behavior): Default subject cleanup MUST
repeatedly strip leading ASCII whitespace, `re:` in any letter case,
colons and leading `[...]` bracket prefixes, then normalize internal
whitespace; raw-subject mode retains the subject without that stripping,
while keep-non-patch mode strips only `[...]` prefixes containing `PATCH`,
a kept prefix not stopping removal of a later one, as `[foo] [PATCH 1/2] y`
gives `[foo] y`.

**REQ-format-patch-charset** (behavior): Metadata and message recoding MUST use
the declared charset and explicit output encoding (supplied as `UTF-8` by
explicit default mail-reading options, with empty string skipping metadata
charset recoding), applying lossless recoding for the supplied codec, while
extracted patch bytes remain unrecoded after transfer decoding.

**REQ-format-patch-encoding-failure** (behavior): An unavailable codec or failed
requested recoding MUST fail as encoding failure with message ordinal,
charset and cause, without replacing invalid bytes or silently using
unconverted metadata.

**REQ-format-patch-scissors** (behavior): Enabled scissors MUST recognize
standard dashed cut-here lines containing a scissors token (`>8`, `8<`,
`>%`, `%<`, or `✂`) unless overridden by a caller-supplied scissors matcher,
discarding the preceding body and resetting in-body header parsing at
the cut, independently of commit cleanup's different scissors rule.

**REQ-format-patch-body-split** (behavior): Extraction MUST recognize
`diff -`, `Index: ` and three-dash (`---`) patch-boundary lines, retain
subsequent patch material including summary and signature as extracted
patch output, and return preceding message body separately from the
subject.

**REQ-format-patch-message-id** (behavior): Reading MUST retain Message-ID as
data and, when requested, append native `Message-ID: <value>` message
text at the native insertion point without manufacturing an absent id.

**REQ-format-patch-quoted-cr** (behavior): Quoted-CR action MUST offer `nowarn`
(the plain uninitialized value), `warn` (supplied by explicit default mail-reading
options) and `strip` for CRLF produced by transfer decoding, retaining
structured warning facts as data and stripping only in `strip` mode.

**REQ-format-patch-read-config** (behavior, refines REQ-config-core): Compatibility
translation MUST translate `mailinfo.scissors`, `mailinfo.quotedCR` and
`i18n.commitEncoding`, with explicit options taking precedence and
disabled recoding skipping metadata charset conversion without disabling
MIME transfer decoding.

## Am steps and publication

**REQ-patch-mail-inputs** (structural): Am MUST accept ordered patch mails or
a supported mailbox, current tip or unborn state, optional reference bindings,
object and graph inputs, an explicit sequence execution mode, resolved
author/committer and date providers, apply and merge values, signing
and hook functions, cancellation and optional event sink.

**REQ-patch-mail-sequence** (structural, refines REQ-merge-sequence-am-kind): Am MUST
execute mail application steps as a sequence of operation kind am,
through the sequence's cursor, immutable resume value and continue,
skip and abandon lifecycle, with no second stop/resume implementation.

> The sequence specification admits am as its fourth operation kind
> and leaves the step, its hooks, its history message and its native
> `rebase-apply` files to this specification; the worktree and native
> state specifications define am's frame and its rebase-apply files.

**REQ-patch-mail-step** (behavior): A mail step MUST extract author and message,
apply its patch to the current tip's tree or an empty tree at unborn,
fall back to a reconstructed-base tree merge only when requested and
direct application fails, then prepare a sole-current-parent commit
or parentless root from the clean result.

**REQ-patch-mail-message** (wire): Commit message assembly MUST use the
extracted subject, one blank line and body with native trailing-space
cleanup, selected Message-ID addition and signoff, preserving the
mail's author name, email, date and zone before explicit date overrides.

**REQ-patch-mail-dates** (behavior): Explicit mail date overrides MUST replace
the mail author time with the supplied current time when author-date override
is selected and copy the resulting author time onto the committer timestamp
when committer-matches-author-date mode is selected, leaving the committer
identity itself as the resolved committer rather than the mail author.

**REQ-patch-mail-empty-mail** (behavior): Mail lacking a patch MUST follow
explicit `stop` (both the plain uninitialized value and explicit default), `drop` or `keep`
policy, with `keep` preparing an empty commit and a stopped mail accepting
explicit allow-empty or skip instead of silently advancing.

**REQ-patch-mail-already-applied** (behavior): A successful three-way fallback
whose result equals the pre-step tree MUST report already-applied and
advance without a commit as native am does, distinct from a caller's
empty continuation after an unresolved stop.

**REQ-patch-mail-stop** (behavior): Failed applicability, unresolved merge or
empty-mail stop MUST return the pending mail, report, prepared message,
completed outcomes and sequence resume state without consuming that
mail or treating conflict markers as a settled tree.

**REQ-patch-mail-continue** (behavior): Continuing MUST use the explicit settled
tree or worktree index to finish the pending mail under its retained
authorship and message, refusing unmerged stages and retaining the
sequence's explicit refusal of an empty continuation without allow-empty
or skip.

**REQ-patch-mail-rerere-input** (structural): Worktree am MUST accept an
explicit optional rerere recorder and its resolved inputs, with no
invocation in worktree-less mail application.

**REQ-patch-mail-rerere** (behavior): A conflicted worktree mail step MUST run
the selected recorder after conflict installation and at continuation
with the resolved files, capturing its index, file and MERGE_RR effects
in the mail step's transition before publishing them and recording
that it ran so recovery uses saved effects without invoking it again,
without a second invocation through the apply or sequence slot, under
REQ-rerere-worktree-guarantee.

**REQ-patch-mail-rerere-clear** (behavior): Worktree am abandonment, skip and
quit MUST call the selected recorder's clear for the pending
operation's tracked paths after their checks pass, recording tracking
withdrawal in the control transition before publication and before
advancing the mail or withdrawing its state, under
REQ-rerere-worktree-guarantee and REQ-rerere-clear-recovery.

**REQ-patch-mail-skip** (behavior): Skipping MUST restore the pending step's
pre-step tip/content through the sequence or worktree control contract,
record the skipped outcome and advance exactly one mail.

**REQ-patch-mail-show** (behavior): Inspecting the pending mail MUST return raw
pending mail bytes (`raw`, both the plain uninitialized value and explicit default) or
extracted patch bytes (`diff`) as selected, without state changes and with
operation precondition failed when no mail is pending.

**REQ-patch-mail-core-publish** (invariant): Explicit staged worktree-less am
MUST prepare objects in memory without early publication, persisting
created objects to the object store and applying any bound final
reference updates through sequence finalization, with computational mode
returning in-memory objects and intents alone and actual updates using
the last effective mail's history message.

**REQ-patch-mail-worktree** (behavior): Worktree am MUST use `.git/rebase-apply/`
worktree state exclusion, readiness, overlap admission, durable installation and
per-step reference transitions, preserving HEAD attachment and a sole
base parent even when MERGE_HEAD coexists.

**REQ-patch-mail-clean-index** (behavior): Starting a worktree mail application
MUST refuse a conflicted index or index tree differing from HEAD as
operation precondition failed, preserving native dirtyindex state
where setup has already recorded the mailbox.

**REQ-patch-mail-state** (wire): Directory am MUST use state-files.md's
rebase-apply numbered mails, next, last, applying marker, patch, msg,
info, final-commit, author-script, options and abort-safety encodings
and their exact start, stop, advancement and cleanup transitions.

**REQ-patch-mail-orig-head** (behavior, refines REQ-merge-state-am-start): Standalone
worktree am start MUST update ORIG_HEAD as REQ-merge-state-am-start states.

**REQ-patch-mail-history** (wire): Each native-equivalent am commit update
MUST carry `am: S`, where S is the final message's first line, under
commit history normalization and explicit action-override rules,
without substituting `commit (am)`.

**REQ-patch-mail-abort** (behavior): Abandonment MUST follow sequence resource
release without a worktree and the worktree's saved-image or native-provenance
abandonment rules with a worktree, retaining unrelated
operations and refusing stale recovery rather than guessing undo data.

**REQ-patch-mail-quit** (behavior): Worktree quit MUST remove the `.git/rebase-apply/`
directory under the worktree state guarantee without resetting HEAD, index or
files, preserving unrelated worktree state files.

## Mail hooks

**REQ-patch-mail-hook-order** (behavior): Am MUST run applypatch-msg on the
assembled message before application, pre-applypatch after clean
application and before commit creation, and post-applypatch after a
successful worktree commit update or at the worktree-less finalization
boundary, without automatically invoking ordinary commit hooks in
addition to those roles.

**REQ-patch-mail-hook-data** (structural): Hooks MUST receive message ordinal,
immutable mail and step context and cancellation, with applypatch-msg
permitted to replace message bytes, pre-applypatch returning acceptance
or refusal and post-applypatch receiving the committed id and update
summary; native script adapters pass `final-commit`'s filename to
applypatch-msg and no arguments to the other two.

**REQ-patch-mail-hook-refusal** (behavior): A failed pre-publication mail hook
MUST end with hook refused and leave the mail pending without a
new commit or reference update, retaining already-installed worktree
content when pre-applypatch refuses after installation.

**REQ-patch-mail-hook-post** (behavior): A post-applypatch failure MUST be a
report beside the completed commit rather than a refusal or rollback,
with worktree-less notifications delivered in created-commit order at
the shared finalization boundary, including publication-only finalization.

**REQ-patch-mail-hook-permission** (behavior): Program adapters MUST obtain
program permission before invocation, while caller in-process functions need none,
and explicit hook-verification bypass skips only applypatch-msg and pre-applypatch.

**REQ-patch-mail-post-permission** (behavior): Selected post-applypatch programs
MUST have permission preflighted before the worktree step's commit
publication or, in worktree-less staged execution, before requested
finalization, with computational execution selecting no post-program.

**REQ-patch-mail-config** (behavior, refines REQ-config-core): Compatibility translation
MUST translate `am.threeWay`, `am.keepcr` and `am.messageid` with native
defaults and explicit-option precedence, together with the mail,
application, identity, signing and hook settings of their owners.

**REQ-patch-mail-formats** (behavior): Input selection MUST support mbox and
mboxrd through mail splitting, stgit and hg through their mail
converters, and stgit-series through ordered source expansion and stgit
conversion, with explicit selection overriding automatic detection
and all resulting mails entering the same am step lifecycle.

## Endings, guarantees and interoperation

**REQ-patch-apply-endings** (behavior): Computation, checking and installation
MUST end in their complete or rejected/conflicted report, invalid
apply options, malformed patch, empty patch refused, patch not
applicable, unsafe path, cancelled, or an error of required source,
conversion, rule, builder, merge, object-store,
index, checkout or operation
state work, each only with its defined cause.

**REQ-patch-apply-guarantee** (invariant): Application MUST give preflight refusal before
any mutation over destination state for its default checks, with installation
then giving the named atomic or per-file target guarantee and any
object-store writes recorded separately, including every way it stops.

**REQ-patch-apply-error-data** (behavior): Application errors MUST retain path,
patch and hunk ordinals, failing preimage condition, whitespace finding
or binary check, completed additions and installation outcomes when
present, without reducing failures to rendered diagnostics.

**REQ-patch-apply-precedence** (behavior): Application MUST reject initially
invalid options and known unsafe paths, then invalid supplied object-id lookup values,
then already-raised cancellation before content reads, retaining
delegated check precedence.

**REQ-patch-apply-live** (behavior): Application MUST succeed when valid finite
inputs meet matching and admission checks or the selected partial or
conflict-result policy, dependencies succeed and cancellation remains
unraised, with installation additionally requiring unchanged bound
state and its target's publication conditions.

**REQ-format-patch-endings** (behavior): Generation, splitting and extraction
MUST end in their specified data or bytes, invalid mail options,
malformed patch mail, encoding failure, cancelled, or an error of
required walks, notes, object reads, tree comparison, line comparison,
patch rendering, ancestry, rules or supplied byte streams, plus file
output's file-tree publication errors, each only with its defined cause.

**REQ-format-patch-validation** (behavior): Mail operations MUST reject invalid
options before cancellation or reads; mailbox syntax the selected reader
cannot interpret fails as malformed patch mail before returning a
complete mail value.

**REQ-format-patch-read-only** (invariant): Mail generation and reading MUST
change no repository or worktree state, with only the explicit output-directory
composition permitted to publish generated files.

**REQ-format-patch-live** (behavior): Mail operations MUST succeed for valid
finite options and supported input bytes when required metadata,
codec, dependency and output demands succeed and cancellation remains
unraised, including empty selections and empty mailbox streams.

**REQ-patch-mail-endings** (behavior): Am operations MUST end in complete or
stopped sequence results, invalid mail options, malformed patch mail,
hook refused, program refused, cancelled, or an error of required
mail reading, application, sequence, commit preparation, worktree,
operation-state, object-store or reference publication, each only with its
defined cause and phase and message ordinal retained.

**REQ-patch-mail-guarantee** (invariant): Am MUST retain sequence's preflight-refusal-before-reference-change
then final-batch guarantee without a worktree,
and worktree `.git/rebase-apply/` state's recoverable guarantees for setup, steps,
continuation, abandonment and quit, reporting all completed effects.

**REQ-patch-mail-precedence** (behavior): Worktree am MUST use worktree
admission precedence, and core am sequence's
invalid-input and cancellation precedence, before callbacks
or publication.

**REQ-patch-mail-live** (behavior): Am MUST return its complete or stopped
result when finite inputs and options are supported, identities and
dependencies are available, callbacks and required storage succeed,
worktree preconditions pass and cancellation remains unraised.

**REQ-patch-mail-cleanup** (behavior): Every ending of these operations MUST
release owned streams and locks and join or stop owned programs,
retaining any durable recovery record.

**REQ-patch-mail-finite** (behavior): Each invocation MUST end for finite
inputs when dependencies and callbacks answer or cancellation stops
them, with stops returned to the caller rather than awaiting input.

**REQ-format-patch-partial** (invariant): Failed byte generation or mail-stream
reading MUST retain a terminal failure without later successful end,
distinguishing delivered prefixes from complete output.

**REQ-patch-apply-cancel** (behavior): Observed cancellation MUST stop before
the next non-cleanup demand, finishing any entered atomic publication step
and retaining recoverable destination state.

**REQ-format-patch-cancel** (behavior): Mail processing MUST stop on observed
cancellation before the next non-cleanup input or output demand.

**REQ-patch-mail-cancel** (behavior): Am cancellation MUST preserve sequence
and worktree publication-boundary rules and report the pending mail and
completed effects rather than consuming an uncommitted step.

> Oracles: patch application across check-only, index+worktree,
> index-only, three-way and reject modes, comparing outcomes, file bytes
> and index stage entries; patch-mail generation round-tripping through
> native `git am` and `git mailinfo` with fixed signature, headers, ids,
> base trailers and MIME boundary; mailsplit and mailinfo extracted
> fields and patches; am commits with fixed identities/times, reflog
> messages and `.git/rebase-apply` state at stops.
> Deliberate differences: unsafe-paths is refused; rejects are structured
> data rather than `.rej` file writes; directory installation is
> recoverable; check-only publishes no objects; three-way results are
> structured data using the tree-merge contract; worktree-less am
> publishes once and defers notifications; callbacks replace implicit
> scripts subject to program permission. Inherited strict codec, source,
> builder and recovery policies apply.
