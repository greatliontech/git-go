# Patches

A patch gives [tree differences](compare.md) and
[line differences](lines.md) a structured data and unified wire byte
representation; it does not change tree comparison or apply a patch to
a worktree. The native baseline is the pinned Git oracle.

Wire formatting requirements below describe newly constructed patches
and replacements derived by changing any field of parsed patch data.
Unchanged parsed wire data instead follows REQ-patch-wire-roundtrip,
preserving its original representation even where canonical generation
would choose different headers, range spellings or compression bytes.

## Terminology

**patch** (term): ordered path changes, each carrying its tree
difference and text hunks, a binary notice or binary payload, plus
resolved construction and rendering options when known.

**patch wire data** (term): the information present in patch bytes:
paths, modes and id spellings where present, scores as percentages,
hunks, binary bodies and representation details needed to reproduce
the bytes, with omitted information explicitly unknown.

**diff driver** (term): a named value containing optional binary
classification, line-diff algorithm, function-name pattern, and
text-conversion function or program with optional caching.

**malformed patch** (term): the error kind caused by invalid patch
syntax, inconsistent headers or hunk counts, invalid quoting or
binary encoding, or inconsistent caller-supplied patch data.

**invalid patch options** (term): the error kind caused by an unknown
binary mode or submodule mode, invalid id abbreviation length, invalid
compression setting, a prefix containing NUL or LF, insufficient
generation metadata, incompatible supplied reconstruction metadata,
directory rows supplied where file differences are required, or a
supplied score-conversion or rendering-projection answer outside its
declared domain, carrying the offending role and value.

**invalid stat options** (term): the error kind caused by invalid line or
content options, a missing content source, directory rows supplied where
file differences are required, or an invalid directory-stat mode or
permille cut-off in summary or directory-stat derivation, carrying the
offending role and value.

**invalid check options** (term): the error kind caused by an invalid
whitespace rule, negative conflict-marker size, invalid line or content
options, a missing content source, or directory rows supplied where file
differences are required in a whitespace check, carrying the offending
role and value.

**diff driver failed** (term): the error kind caused by failure to
invoke or complete a selected text conversion, including a nonzero exit
status or incomplete output.

**stat entry** (term): one path change's structured summary record:
paths and status metadata, added and deleted text line counts or
binary old/new byte sizes, and binary, unmerged and interesting flags.

**whitespace finding** (term): a structured check record naming a path,
a one-based new-side line number, the whitespace error, conflict
marker or missing-newline kind found there, the active whitespace rule
flags and any added line bytes.

## Inputs and successful data

**REQ-patch-construct-data** (structural): Patch data MUST be directly
constructible from ordered changes, validated partitions or supplied
hunks and explicit metadata without invoking a text parser or renderer,
with absent generation metadata retained as unknown rather than invented.

**REQ-patch-sequence-projection** (behavior): Constructing text hunks from
a line partition MUST use an explicit mapping of its line ranges
and any uncompared gaps to byte and line coordinates, refusing unavailable
required mappings as invalid patch options.

**REQ-patch-stage-provenance** (invariant): Constructed patch data MUST
retain entry and mode provenance, detection policy and
score scheme, and the line comparison's selected stages and suppressed
edits when supplied, independently of what its chosen wire form carries.

**REQ-patch-render-projection** (behavior): Rendering detection data MUST
use an explicitly selected projection into the wire format, retaining any
non-injective name mapping or score conversion in non-wire provenance and
refusing missing required projection inputs as invalid patch options
rather than silently guessing.

**REQ-patch-score-conversion** (behavior): A supplied conversion to Git's
similarity scale MUST yield a value in zero through 60000 before the
renderer uses it, with an invalid answer reported as invalid patch options
and a missing required conversion as capability unavailable.

**REQ-patch-reconstruction-status** (behavior): Patch data MUST retain its
reconstruction status and input provenance independently of syntax validity,
with normalized equivalence, suppressed edits, converted content and
unavailable byte mappings preventing an unestablished byte-exact claim.

**REQ-patch-application-distinction** (invariant): Parsing or rendering
success MUST NOT certify applicability to a particular target, nor
byte-exact reconstruction of original content from a review-only or
lossy projection.

**REQ-patch-inputs** (structural, refines REQ-config-core): Patch construction
MUST take ordered tree differences, the needed side content or object
source, resolved line and patch options, attribute rules and drivers
when supplied, and cancellation, without consulting ambient state.

**REQ-patch-nondirectory** (behavior): Patch construction from tree
comparison MUST use its files-only recursive differences, rejecting
directory rows as invalid patch options rather than reading directory
objects as file content.

**REQ-patch-order** (behavior): Patch construction MUST retain comparison
order and detection pairings, without rerunning rename or copy
detection or broadening a pathspec selection.

**REQ-patch-content** (behavior): Each content-bearing change MUST carry
its line difference or binary difference, with metadata-only changes
carrying empty text hunks rather than invented content changes.

**REQ-patch-options-data** (behavior): Constructed patches MUST retain
their resolved options as data, including selected algorithm, identity
flags, context, driver identity, prefixes and per-id abbreviation
lengths, separately from what their wire bytes encode.

**REQ-patch-worktree** (behavior, refines REQ-content-filter-apply-diff): Worktree
regular-file inputs MUST undergo comparison-only inbound conversion
before stored-form comparison, after size admission using the original
file metadata size specified in lines.md, without refreshing the index.

**REQ-patch-links** (behavior): Symbolic links MUST compare and render
their target bytes as content without following the target or applying
regular-file conversions.

**REQ-patch-submodule** (behavior): Short submodule rendering MUST use a
synthetic LF-terminated `Subproject commit <full-id>` line for each
present side, with git's `-dirty` suffix only when supplied dirty
worktree state requires it, without reading the referenced commit.

> Submodule log and inline repository diffs are porcelain compositions.
> The core's submodule option is short; callers asking for `log` or
> `diff` select that separate porcelain operation, without fallback.

**REQ-patch-typechange** (behavior): A type change among regular file,
symbolic link and submodule MUST render as a deletion followed by an
addition for that path while retaining its single type-change
provenance.

## Ordinary patch bytes

**REQ-patch-header** (wire): Each emitted ordinary path section MUST
begin with `diff --git <old-label> <new-label>` and LF, using both
path labels even for addition or deletion, never `/dev/null` there.

**REQ-patch-prefix** (wire): Patch labels MUST prepend the resolved typed
source and destination prefixes—defaulting to `a/` and `b/` and
admitting empty or custom prefix strings—after stripping any supplied
relative directory prefix and its trailing `/` from non-`/dev/null`
relative paths.

**REQ-patch-modes** (wire): Mode changes MUST use six-digit octal
`old mode` then `new mode` lines, or `new file mode` for an addition
and `deleted file mode` for a deletion, in git's header order.

**REQ-patch-movement** (wire): Renames and copies MUST render similarity
as the rename score times 100 divided by 60000, rounded down, followed
by `%`, then `rename from` and `rename to`, or `copy from` and
`copy to`, with unprefixed paths C-quoted by the same quoting rules
as labels.

**REQ-patch-rewrite** (wire): A retained rewrite score MUST render as
git's `dissimilarity index <percent>%` header and complete-rewrite
body, rather than an independently recomputed line similarity.

**REQ-patch-index** (wire): Changes with different ids MUST render
`index <old>..<new>` using lowercase id prefixes and an all-zero
spelling for an absent side, appending the mode only when both modes
are equal and nonzero, and omitting that line when git omits it for
an id-equal mode change or exact rename or copy.

**REQ-patch-abbrev** (structural): The renderer MUST accept an abbreviation
capability or resolved abbreviation lengths for each id without searching
an object store directly, admitting lengths from four through the hash
format's full width.

**REQ-patch-full-index** (wire): Full-index rendering MUST use complete
ids on index lines; binary-payload rendering also uses complete ids
on its binary sections independently of text sections' abbreviation.

**REQ-patch-abbrev-config** (behavior, refines REQ-config-core): Core patch
rendering MUST accept pure typed abbreviation options without `git
config` key names, with configuration translation resolving
`core.abbrev` using git's auto, numeric and false/full forms and
computing per-id unique lengths against the supplied store inventory.

> Auto begins at max(7, ceil((msb(N) + 1) / 2)), with msb(0)=0 and
> N the approximate object count, then extends each id independently
> until unique, capped at the hash width. A numeric value supplies the
> minimum; zero/false requests full ids. A single fixed length for
> every id cannot handle prefix collisions across an arbitrary store.

**REQ-patch-labels** (wire): Text bodies MUST introduce hunks with
`--- <old-label>` and `+++ <new-label>`, substituting `/dev/null`
only for an absent side, appending a tab before LF when the complete
label contains an ASCII space, whether quoted or unquoted and whether
the space came from a path or prefix, never for `/dev/null`.

**REQ-patch-hunk-header** (wire): An ordinary hunk MUST begin with
`@@ -<old-range> +<new-range> @@`, optional space and function text,
then LF, representing a positive range by start plus one and count,
omitting `,1`, and representing an empty range by its zero-based
boundary followed by `,0`.

**REQ-patch-hunk-lines** (wire): Ordinary hunk body records MUST prepend
space, `-` or `+` for context, removal or addition respectively to the
original line bytes, preserving removal-before-addition order within an
edit, except when an empty-context indicator is suppressed.

**REQ-patch-blank-empty** (wire): With suppress-blank-empty enabled,
ordinary empty context records consisting of LF alone MUST omit their
leading space indicator while preserving the LF, without changing hunk
extents or summary counts.

**REQ-patch-no-newline** (wire): A body record lacking terminal LF MUST
be followed by an output LF and the LF-terminated line
`\ No newline at end of file`, without counting that marker as content.

**REQ-patch-no-empty-section** (behavior): A content-only change whose
selected line options suppress every hunk MUST emit no path section,
while retaining required rename, copy, mode and presence headers.

**REQ-patch-quoting** (wire): Path quoting MUST follow git's C-style
quoting of the complete label: double quotes and backslashes escaped,
control bytes escaped by git's short escapes or three-digit octal,
and bytes at least 0x80 octal-escaped when quotePath is true but
otherwise preserved, with outer quotes exactly when quoting is needed.

**REQ-patch-render-config** (behavior, refines REQ-config-core): Core patch
rendering MUST accept pure typed option values, with configuration
translation resolving `core.quotePath`, `diff.noPrefix`,
`format.noPrefix`, `diff.srcPrefix`, `diff.dstPrefix`,
`diff.mnemonicPrefix` and `diff.suppressBlankEmpty` into those typed
rendering options using git's prefix precedence and defaulting
suppress-blank-empty to false.

## Binary patch bytes

**REQ-patch-binary-notice** (wire): The default binary representation
MUST be `Binary files <old-label> and <new-label> differ` followed
by LF, with `/dev/null` for an absent side and no invented text hunks.

**REQ-patch-binary-request** (behavior): Explicit binary-payload
construction MUST read the required complete old and new content,
even when automatic classification used only sizes, treating absent
sides as empty and preserving required read failures.

**REQ-patch-binary-bodies** (wire): Binary payloads MUST begin with
`GIT binary patch` and LF, followed by a forward body and reverse body,
each a `literal <n>` or `delta <n>` header, LF, encoded compressed
records and an empty LF-terminated line.

**REQ-patch-binary-choice** (wire): Each direction MUST apply the
literal-versus-delta size selection: compress the target, attempt delta
encoding only when both sides are nonempty and bounded by the compressed
literal size, then select delta only if its compressed size is strictly
less than the literal's compressed size.

**REQ-patch-binary-length** (wire): A literal header MUST count target
bytes, while a delta header counts uncompressed delta-program bytes,
not the reconstructed target length or compressed length.

**REQ-patch-binary-delta** (wire): Delta bytes MUST use Git's pack-delta
base-size and result-size variable integers followed by copy and
insert instructions, retaining forward and reverse programs as data.

**REQ-patch-binary-compression** (wire): Binary body compression MUST
encode each payload as a single complete RFC 1950 DEFLATE stream at the
resolved compression level with a window of at most 32 KiB, no preset
dictionary, a valid Adler-32 checksum and no trailing bytes.

**REQ-patch-compression-config** (behavior, refines REQ-config-core): Core
binary-patch rendering MUST accept a typed zlib compression level, with
compatibility translation resolving binary-patch compression from
`core.looseCompression` if set, otherwise `core.compression`, otherwise
level 1, accepting -1 for zlib's default level 6 and levels 0 through 9.

> Independent RFC 1950 DEFLATE compressors can emit different valid bit
> sequences for the same uncompressed input and compression level;
> compressed binary-patch interoperation holds at the RFC 1950 + base85
> + `git apply` level rather than raw DEFLATE bit identity. Reading
> preserves the encoded body rather than recompressing it during an
> unchanged render. The default level is 1 when both settings are
> absent, not zlib's default level 6.

**REQ-patch-base85** (wire): Compressed bytes MUST be emitted in groups
of at most 52 bytes per line, preceded by `A` through `Z` for lengths
1..26 or `a` through `z` for 27..52, encoding each zero-padded
big-endian four-byte group as five base85 digits and ending with LF.

**REQ-patch-base85-alphabet** (wire): Base85 digits MUST use, in order,
`0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz`
followed by `!#$%&()*+-;<=>?@^_`, one backtick, then `{|}~`.

## Drivers

**REQ-patch-driver-values** (structural): Driver lookup MUST expose
function-name expressions and flags as immutable data, not only as
executable callbacks or process-global registrations.

**REQ-patch-driver-builtins** (behavior): Built-in driver data MUST expose
an immutable, deterministically ordered catalog of common language extended
regular-expression function-heading patterns plus a `default` entry selecting
the default heading recognizer with no regular expression, while remaining
overridable and extensible by caller-supplied drivers.

**REQ-patch-driver-config** (behavior, refines REQ-config-core): Core patch
and line operations MUST accept pure typed driver values, with
driver-configuration translation mapping `diff.<driver>.textconv`,
`.cachetextconv`, `.binary`, `.algorithm`, `.funcname` and `.xfuncname`
to resolved driver values with git's defaults, configuration ordering
and exact driver-name matching, using the explicitly selected
[matching profile](../contracts/regex.md) and supplied locale, C by
default, with BRE for `.funcname` and ERE for `.xfuncname`, with
default driver compilation selecting the POSIX profile, exact-native
compilation selecting a supplied provider matching the chosen
native-libc profile, and capture group 1, when present, exposed under
that provider's capture semantics; an unavailable required profile is
reported as capability unavailable rather than substituted.

> The POSIX capture rule differs from glibc's partition for ambiguous
> groups: `(a|aa)(a?)` on `aa` yields group 1 `aa` under POSIX but `a`
> under the pinned glibc profile. Default and exact-native driver selection
> therefore produce different hunk-header text for that xfuncname.

**REQ-patch-driver-select** (behavior): Per-path driver selection MUST
follow the resolved `diff` attribute statelessly, preferring the
old-side function pattern to the new-side pattern and resolving line
algorithm precedence in order of explicit caller algorithm, selected
driver algorithm, configured `diff.algorithm` and Myers.

**REQ-patch-driver-permission** (behavior, refines REQ-host-program-refused):
A selected text-conversion step that would run an external program
without permission MUST fail with program refused carrying program,
role and path, unless the caller explicitly selected skipping that
step.

**REQ-patch-driver-skip** (behavior, refines REQ-host-skip-explicit): An
explicitly skipped text-conversion step MUST use the original
comparison bytes without invoking the skipped program or requiring
program permission.

**REQ-patch-driver-function** (behavior, refines REQ-host-own-function):
Caller-supplied in-process driver capabilities (text converters and
textconv caches) MUST be invoked without consulting program permission.

**REQ-patch-textconv** (behavior): Enabled text conversion MUST receive
the side's content in a temporary file argument and use the program's
complete standard output as text for line comparison after a zero exit,
retaining original object ids in patch headers.

**REQ-patch-cache** (invariant, refines REQ-operations-no-implicit): Text
conversion MUST use a cache only when the caller explicitly supplies
one, keyed by content identity and conversion identity including
command changes, with no implicit notes objects or references written.

**REQ-patch-cache-equivalence** (invariant): Cache hits MUST yield the
same bytes as uncached conversion for the supplied conversion identity,
without turning a cached output into permission to run a denied program.

> A cache hit invokes no program and needs no permission to invoke one.
> Cache ownership and persistence belong to the explicit caller input;
> `cachetextconv=true` alone does not create a persistent cache here.
> Textconv output is review data and need not form an applicable patch.

## Reading patches and round trips

**REQ-patch-read-inputs** (structural): Patch reading MUST take bytes,
an optional explicit hash format, cancellation and optional explicit prefix
and provenance information without accessing paths or resolving ids in a
repository.

**REQ-patch-read-ordinary** (behavior): Reading MUST accept the ordinary
Git and traditional unified headers and hunks accepted by git apply's
patch grammar, including renames, copies, mode-only sections, quoted
paths, new/deleted empty files and missing-final-newline markers.

**REQ-patch-read-data** (behavior): Reading MUST return patch wire data
with available semantic fields decoded—admitting index-line lowercase
hexadecimal prefixes of lengths four through the explicit hash format's
full width when a hash format is supplied, or four through 64 without
coercing 40-digit prefixes to `sha1` when the hash format is unset
(populating full ids only when an explicit hash format is supplied or a
64-digit spelling unambiguously identifies `sha256`)—while preserving
absent full ids, unrounded scores, omitted content and construction
options as unknown unless supplied explicitly, rather than inventing them.

**REQ-patch-read-prefix** (behavior): Reading MUST preserve raw labels
and decode root-relative paths using supplied prefix information or
git's conventional single-component prefix interpretation, retaining
ambiguous labels as such when no unique interpretation is available.

**REQ-patch-read-no-path-access** (invariant): Reading MUST perform no
filesystem access for a patch path, including absolute paths or `..`,
leaving application and outside-root checks to its separate consumer.

**REQ-patch-read-binary** (behavior): Reading MUST decode base85 and zlib
binary bodies into literal or delta data, validating alphabet, record
length, integer range, complete compressed stream and declared inflated
length, retaining delta base/result lengths without requiring a base.

**REQ-patch-read-invalid** (behavior): Invalid headers, conflicting side
facts, malformed escapes, truncated bodies, impossible range counts,
misplaced no-newline markers or invalid binary data MUST fail as
malformed patch carrying byte offset, section and cause.

**REQ-patch-read-notice** (behavior): Reading a binary notice MUST retain
it as a notice with unknown payload, never manufacture an empty binary
body or claim that the notice suffices to apply the change.

**REQ-patch-wire-roundtrip** (invariant): Reading then rendering unchanged
accepted patch wire data MUST reproduce its exact bytes, including
id abbreviation, header spelling and order, quoting, hunk labels,
binary compression and any retained surrounding nonpatch text.

**REQ-patch-modified-render** (behavior): Rendering a replacement derived
by changing any field of parsed patch data MUST use canonical
generation for the entire replacement, with explicit resolved options
and any missing generation metadata supplied by the caller, rejecting
insufficient metadata as invalid patch options rather than reusing
stale preserved bytes.

**REQ-patch-data-roundtrip** (invariant): Rendering then reading a
constructed structured patch MUST reproduce its wire data, and its
full semantic data when the original non-wire provenance and options
are supplied to the reader as reconstruction metadata.

> The wire is not injective: algorithms can give identical hunks;
> abbreviated ids omit digits; percentages omit score remainders;
> an exact rename omits both ids; type changes become two sections.
> No byte-only reader can recover those facts. Reconstruction metadata
> includes those identities, original grouping and construction options.
> Supplying conflicting metadata is invalid patch options. Empty input
> is an empty patch; accepting it differs from plain git apply, which
> requires `--allow-empty`. Parser success asserts syntax, not that a
> target worktree matches or that applying the patch is safe.

## Summary, directory-stat and whitespace-check data

**REQ-patch-numstat** (behavior): Summary data MUST provide git's numstat
selection and counting over the selected algorithm's validated edits,
using the selected whitespace, ignore-matching expressions, patience
anchors, context and inter-hunk context options without function-context
expansion, with binary counts unavailable,
old/new names retained for movement and zero counts for mode-only
changes and exact renames or copies.

**REQ-patch-stat-data** (behavior): Summary data MUST expose binary
old/new byte sizes and git's shortstat changed-file count and total
text insertions and deletions derived from those selected edits,
preserving git's treatment of empty, mode-only, movement, type-change
and submodule changes.

**REQ-patch-stat-native** (behavior): With the supplied Git comparison,
detection and line profiles and any of their four built-in algorithms,
summary counts MUST equal git's numstat and shortstat for
the same inputs and stat options, classifying the original comparison
content without text conversion and without explicit force-text
selection, while honoring attributes and driver binary settings, apart
from the deliberate cache-independent size classification and
non-wire edit-selection or rename-similarity heuristic tie-breaks
permitted by REQ-patch-native and REQ-conformance-nonwire-heuristics,
with no native count identity imposed on a supplied algorithm's different edits.

> Summary counts use native stat selection, not a count of rendered
> prefix characters: context and missing-newline markers do not count,
> and type-change sections do not invent two comparison paths.
> A NUL-containing original can therefore have unavailable binary
> summary counts while textconv or explicit force-text produces a text
> patch. Summary-only derivation does not invoke a textconv program.

**REQ-patch-stat-entries** (behavior): Structured summary derivation MUST
produce one stat entry per selected non-directory change in comparison
order, marking a pair with status `X` uninteresting, a pair with an
absent side unmerged only when it is an unmerged index pair, a binary
pair with both sides' byte sizes and unavailable line counts, omitting a
same-path modification whose selected edits add and delete nothing and
whose modes are equal from changed-file totals, and counting a retained
complete rewrite as all old lines deleted and all new lines added.

**REQ-patch-dirstat-params** (behavior, refines REQ-config-core): Core
directory-stat computation MUST accept pure typed parameters selecting
the damage mode (`changes`, `lines` or `files`), cumulative parent
rollup boolean and integer permille cut-off (defaulting to `changes`,
noncumulative and `30` permille / `3%`), while configuration translation
parses `diff.dirstat`'s comma-separated parameter list (`changes`,
`lines`, `files`, `cumulative`, `noncumulative` and a percentage cut-off
number with an optional fraction of which only the first digit counts,
later items overriding earlier ones) and refuses unknown items or
out-of-range cut-offs as invalid stat options or configuration
conversion errors.

**REQ-patch-dirstat-damage** (behavior): Directory-stat computation MUST
return structured directory entries without terminal text rendering by
assigning each selected non-directory change its damage—zero for equal
ids, one in `files` mode, in `changes` mode the old size less the bytes
REQ-tree-compare-shared-count counts as copied plus the bytes
REQ-tree-compare-added-count counts as added (an absent old side giving
the new size, an absent new side the old size, raised to one when zero),
and in `lines` mode the stat entry's added plus deleted lines with a
binary entry's byte sizes summed and divided by 64 rounding up—sorting
damaged paths in unsigned-byte order, visiting directories depth-first,
and emitting each non-root directory whose entries did not all come from
a single child directory and whose integer permille
`floor(dir_damage * 1000 / total_damage)` reaches the cut-off (counting
an emitted directory's damage toward its parent only when cumulative
directory rollup is enabled, and returning an empty list when total
damage is zero).

**REQ-patch-check-inputs** (structural): A whitespace check MUST take
the differences together with the per-path whitespace rule and
conflict-marker size resolved under REQ-patch-apply-whitespace-action
and REQ-merge-content-marker-attribute respectively, yielding
structured findings without prose descriptions or terminal line
formatting.

**REQ-patch-check-scan** (behavior): The check MUST examine only the new
side, skip a pair whose new side is absent or classified binary, walk
the line difference with one context line numbering new-side lines from
each hunk's new start, report on an added line a conflict marker of the
resolved size and each whitespace violation enabled by the rule, report
a missing final newline after an added line when the rule includes it
and the new side is not a symbolic link, and report under the
blank-at-eof rule the first of the new trailing blank lines added.

**REQ-patch-check-result** (behavior): A whitespace check result MUST
report structured findings—each carrying the path, one-based new-side
line number, finding kind, active whitespace rule flags and added line
text—together with a boolean error-presence flag indicating whether any
finding was produced, without formatting human-readable diagnostic lines.

> Data oracles: `git diff --numstat`, `--shortstat`,
> `--dirstat=<params>` and `--check`, with `--no-color`.

## Read-only behavior and events

**REQ-patch-no-write** (invariant, refines REQ-operations-no-implicit):
Constructing, reading and rendering patches MUST alter no objects,
references, index entries, fingerprints or worktree files, with only
explicit caller cache updates and program-adapter temporary files
permitted as auxiliary effects.

**REQ-patch-cleanup** (behavior): Completion, failure or cancellation
MUST release owned streams, remove adapter temporary files and finish
or stop per-call programs before returning, except that failed
temporary-file removal ends in storage failure carrying each retained
temporary path and the cleanup cause.

**REQ-patch-events** (behavior, refines REQ-operations-program-output): Driver
diagnostic output MUST reach a caller-supplied destination as data
carrying driver, role, path and bytes, with successful content on stdout
retained as result data and no writes to ambient standard streams.

> No comparison-progress event is defined. Omitting a diagnostic
> destination discards messages without changing the result.
> Changing-operation guarantees are not applicable to repository state:
> these operations alter none.
> Caller functions and permitted external programs own their effects.

## How operations end

**REQ-patch-success** (behavior): Successful construction, reading,
rendering or summary derivation MUST yield its complete specified
data or byte result, including an empty result where appropriate.

**REQ-patch-outcomes** (behavior): These operations MUST end in success,
invalid patch, stat or check options, malformed patch, diff driver
failed, program refused, invalid pattern, cancelled, or an error of
required tree comparison, line comparison, attribute evaluation,
conversion or source reading, with storage failure for adapter
temporary-file access or explicit cache access failure, each only when
its defined cause is present.

**REQ-patch-kinds** (behavior): Invalid patch, stat and check options,
malformed patch and diff driver failed MUST each be distinguishable from
every other error kind and carry the offending option, section or driver
and cause.

**REQ-patch-driver-failure** (behavior): A failed selected driver MUST
fail construction with diff driver failed, retaining its underlying
invocation or exit cause, without falling back to built-in output.

**REQ-patch-partial** (invariant): A failure after partial byte delivery
MUST remain a failed rendering, with no subsequent bytes or successful
end, rather than a complete patch with missing sections.

## When success is owed

**REQ-patch-live** (behavior): Construction, reading, rendering and
summary derivation MUST succeed when their finite inputs satisfy the
defined grammar and option domains, required metadata is consistent,
reads, required auxiliary storage and explicit cache demands succeed,
required provider capabilities are present, permitted selected drivers
and supplied functions succeed with valid answers, every required text
comparison fits its resolved comparison
size limit and cancellation remains unraised.

**REQ-patch-finite** (behavior): Each operation MUST end after finitely
many steps when required reads, explicit cache calls and supplied
functions end, and invoked programs answer or cancellation stops them.

## Errors owed ahead of others

**REQ-patch-precedence** (behavior): Each operation or subsequent request
MUST reject invalid resolved options first, then already-raised
cancellation before reads, parsing or program invocation, retaining
inherited input-error precedence when beginning a delegated object or
comparison request.

## Interoperation

**REQ-patch-native** (wire): Structured patch rendering using the supplied
Git comparison, detection and line profiles with their built-in algorithms
MUST match the pinned Git oracle on headers, binary notices, mode lines,
index lines, quoting, prefixes, and byte-exact parse-then-render round-trips
of oracle patch bytes, while newly generated text and binary patch bodies
conform to REQ-patch-header through REQ-patch-base85-alphabet and apply
cleanly in forward and reverse directions under native `git apply`
(`--unidiff-zero` for zero-context patches) to reproduce exact target
content and modes, with default rendering retaining the explicit
size-classification independence in lines.md and POSIX capture semantics
under REQ-patch-driver-config.

> Oracles are `git diff --no-color --no-ext-diff <old> <new>` and
> `git apply` (`--index`, `-R`, `--check`, `--unidiff-zero`) with
> matching `-U`, whitespace, algorithm, prefix, abbreviation,
> rename/copy and binary options.
> Use C locale and explicit attribute/configuration inputs. Verify newly
> generated text and binary patches apply forward and in reverse (`-R`)
> with `git apply` to produce identical trees and blobs, and verify
> parsing and rerendering oracle bytes (including binary patches) matches
> byte-for-byte. Binary notices and textconv output do not promise
> application success.
