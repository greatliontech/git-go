# Line differences

Content comparison complements [tree comparison](compare.md).
It accepts bytes or reads blobs through an
[object source](../object/source.md). [Patches](patches.md) give its
results a wire representation. This document defines the supplied Git
line profile (for byte and blob inputs),
covering standard line-diff algorithms, whitespace identity rules, boundary
compaction, ignorable-edit suppression, and unified-hunk interoperability with
Git patches.

## Terminology

**diff line** (term): a nonempty byte sequence ending at and including
its first LF, or the final nonempty sequence without LF; its original
bytes and whether it ends in LF are retained.

**line identity** (term): a line's equivalence class under the selected
identity rule, independent of its original spelling; the Git line profile
supplies the whitespace rules below.

**line difference** (term): ordered hunks for old and new byte
sequences, each holding the removed old ranges, added new ranges,
context ranges, original line bytes and final-LF facts, together with
the options producing them and added and removed line counts.

**line hunk** (term): a group of changed ranges and surrounding
context, with one old and one new extent and optional function text;
ranges in data use zero-based starts and nonnegative line counts.

**binary difference** (term): a content comparison classified binary,
carrying the two sides' available identities, sizes and presence,
without text hunks; binary payloads are an explicit patch option.

**invalid line options** (term): the error kind caused by an unknown
algorithm or classification choice, negative context or size threshold,
negative comparison size limit, an invalid ignore-matching expression,
or an invalid function pattern or its regular-expression flags.

**line algorithm failed** (term): the error kind caused by a supplied
algorithm reporting failure instead of returning its range answer.

**comparison too large** (term): the error kind caused by either side
of a required text comparison exceeding the resolved comparison size
limit, measured after enabled content conversions and before tail trim.

## Inputs and successful results

**REQ-line-diff-profile-boundary** (structural): The Git line profile MUST
remain an explicit supplied composition, with its named algorithms
(Myers, Minimal, Patience, Histogram) implemented as values of an open
line-comparison algorithm capability interface and surrounding stages
separately selectable.

**REQ-line-diff-inputs** (structural, refines REQ-config-core): Content comparison
MUST take old and new byte inputs or blob sides, resolved options,
optional attribute answers and drivers, an algorithm capability value and a
cancellation signal, without consulting ambient configuration.

**REQ-line-diff-source** (structural, refines REQ-object-source-typed-acquisition): Blob-side
comparison MUST accept any object source meeting its contract.

**REQ-line-diff-absent** (behavior): An explicitly absent side MUST act as
empty content without an object lookup.

**REQ-line-diff-split** (behavior): Splitting MUST produce the diff lines in
byte order, with empty content producing no lines and a final LF
producing no extra empty line.

**REQ-line-diff-bytes** (invariant): Comparison MUST preserve original bytes
and final-LF facts independently of line identities, without encoding
conversion, CRLF normalization or treating a NUL as end of content.

**REQ-line-diff-algorithms** (structural): Line comparison MUST accept any
implementation of the open line-comparison algorithm interface, with the
built-in native Git algorithms (Myers, Minimal, Patience and Histogram)
supplied as standard implementations and Myers the default when none is
specified.

**REQ-line-diff-algorithm-native** (behavior): Each built-in algorithm
composed under the Git line profile (Myers, Minimal, Patience, and Histogram)
MUST return a valid contiguous non-overlapping partition over line identities,
with Minimal producing a minimum-length edit script, Myers producing a
shortest-edit or heuristic-bounded edit script, Patience anchoring unique
common lines via longest increasing subsequence, and Histogram anchoring
low-frequency common lines with deterministic fallback when no low-frequency
common anchor exists.

> Myers is the fast default; minimal requests an exact shortest edit script;
> patience anchors unique common lines; histogram extends anchoring to
> low-frequency common lines. Any valid edit partition respecting these
> algorithmic guarantees is permitted (exact heuristic tie-breaking is not
> wire-forced; see `REQ-conformance-nonwire-heuristics`). Merge selects its own
> default, histogram; its 1072693248-byte text-comparison limit (1 GiB minus
> 1 MiB) also bounds diff, independently of the automatic binary threshold.
> Forced text does not bypass that comparison limit.

**REQ-line-diff-options** (structural): Line options MUST admit independent
whitespace flags, indent heuristic, nonnegative context and inter-hunk
context counts, function context and a function-name pattern value, with
default options supplying no whitespace flags, heuristic on, context three,
inter-hunk context zero, function context off, default function-heading
recognition, empty ignore-matching and patience-anchor lists, and comparison
size limit 1072693248 bytes while uninitialized scalar fields represent
literal zero or false.

**REQ-line-diff-config** (behavior, refines REQ-config-core): Core line-comparison
operations (over bytes or blobs) MUST accept pure typed
options without `git config` key names, with configuration translation
mapping `diff.algorithm`, `diff.indentHeuristic`, `diff.context`,
`diff.interHunkContext` and `core.bigFileThreshold` to those resolved
typed options using git's accepted values and precedence while
retaining the configuration error kind and origin on invalid values.

**REQ-line-diff-anchors** (behavior): Patience with anchor prefixes MUST favor
common lines occurring once on each side and starting with any supplied prefix
as pinned anchors in the longest increasing subsequence, falling back cleanly
to a valid partition when anchor prefixes conflict or match no unique common
lines.

## Identity and whitespace

**REQ-line-diff-exact-identity** (behavior): Without whitespace flags, line
identity MUST mean exact byte equality including the terminal LF.

**REQ-line-diff-whitespace-bytes** (behavior): Whitespace comparison MUST use
exactly git's byte whitespace set: HT, LF, CR and ASCII space, with VT,
FF and Unicode whitespace remaining significant.

**REQ-line-diff-all-space** (behavior): Ignore-all-space MUST equate lines
after ignoring every byte in the specified whitespace set, as
`--ignore-all-space` does.

**REQ-line-diff-space-change** (behavior): Ignore-space-change MUST equate
nonempty interior runs of the specified whitespace bytes regardless
of length or spelling and ignore trailing whitespace, distinguishing
no interior whitespace from a nonempty run, as
`--ignore-space-change` does.

**REQ-line-diff-space-eol** (behavior): Ignore-space-at-eol MUST ignore only
trailing bytes of the specified whitespace set, retaining interior
bytes unchanged.

**REQ-line-diff-cr-eol** (behavior): Ignore-cr-at-eol MUST compare line identities
after removing one terminal LF and, only when that LF was present, one
immediately preceding CR, retaining all other bytes and keeping a lone CR
at the end of an incomplete line significant. Thus `x`, `x\n` and
`x\r\n` share an identity, while `x\r` has a different identity.

**REQ-line-diff-space-precedence** (behavior): Combined identity flags MUST
select the strongest in order all-space, space-change, space-at-eol,
cr-at-eol, rather than apply incompatible sequential rewrites.

**REQ-line-diff-blank** (behavior): Ignore-blank-lines MUST mark an edit
ignorable only when every added and removed line meets git's blank
test: length at most one without an identity whitespace flag, or
entirely bytes of the specified whitespace set with any identity
whitespace flag.

**REQ-line-diff-ignore-matching** (behavior): Ignore-matching-lines MUST
mark an edit ignorable when every added and removed line matches at
least one supplied expression, without clearing edits already marked
by ignore-blank-lines, as `-I` and `--ignore-matching-lines` do.

**REQ-line-diff-ignore-patterns** (behavior): Ignore-matching expressions
MUST use the [POSIX engine](../contracts/regex.md) in ERE in the
supplied locale, C by default, with newline mode, matched against each
original line including its LF when present, with repeated options
supplying alternative expressions.

**REQ-line-diff-matching-provider** (structural): Direct comparison options
MUST accept supplied matching predicates for ignored lines and supplied
function-heading matchers without regex text.

**REQ-line-diff-matching-adapter** (structural): Git pattern adapters MUST
receive their matching provider explicitly, with exact compatibility
selecting the native-libc profile.

**REQ-line-diff-matching-failure** (behavior): Matching failures MUST retain their
cause and line role.

**REQ-line-diff-matching-unavailable** (behavior): Missing provider capabilities MUST give capability
unavailable rather than fallback or no match.

**REQ-line-diff-blank-context** (behavior): Ignorable edits MUST be suppressed
or retained by git's hunk grouping and function-context rules, without
removing their lines before algorithm selection.

> Blank suppression is not identity normalization. Git even treats a
> one-byte incomplete line as blank with this flag. Ignored whitespace
> changes need not reconstruct the new raw bytes by applying the
> visible edits to the old bytes; equality is the selected identity.

## The algorithm seam

**REQ-line-diff-partition-contract** (invariant):
Line partitions MUST form a valid contiguous, non-overlapping cover of both
line sequences, with the following line-specific requirements expressing
that validation in line coordinates.

**REQ-line-diff-function-input** (structural): A supplied algorithm MUST
receive the two ordered sequences of line identities and cancellation,
and return an ordered partition into matched and changed range pairs
or a reported failure, without owning splitting or rendering.

**REQ-line-diff-function-validate** (invariant): The library MUST validate the
whole supplied answer before using any of its ranges in a difference,
patch, merge or attribution result.

**REQ-line-diff-range-bounds** (invariant): Every returned range MUST lie
within its corresponding input sequence, with a nonnegative length
and no pair empty on both sides.

**REQ-line-diff-range-order** (invariant): Returned nonempty ranges MUST be
strictly increasing on each side, without crossing or overlapping;
an empty insertion or deletion side denotes its current boundary,
not a consumed line or permission to move that boundary backwards.

**REQ-line-diff-range-equal** (invariant): Each matched pair MUST have equal
positive lengths and equal line identities at corresponding positions.

**REQ-line-diff-range-cover** (invariant): The ordered range pairs MUST cover
both sequences exactly once, including their prefixes and suffixes,
with empty answers valid only for two empty sequences.

**REQ-line-diff-range-refusal** (behavior): An answer failing any range rule
MUST fail comparison with invalid algorithm answer naming the first
violated rule in the order bounds, order, equality, coverage, and the
first invalid pair or uncovered boundary for that rule, using an
end-of-answer location for missing suffix coverage, without yielding
a difference.

**REQ-line-diff-function-failure** (behavior): A supplied algorithm's reported
failure MUST fail comparison with line algorithm failed carrying its
cause, except a cancellation failure retains cancelled.

**REQ-line-diff-function-surrounding** (behavior): Supplied algorithms MUST
when invoked through the Git line profile use its splitting, identity, tail trim,
boundary compaction, blank and matching-line suppression and context
as built-ins, with patience anchors applying only to patience.

> The seam promises valid identity-level edits, not minimal edits or
> Git-identical choices. An insertion has an empty old range and a
> deletion an empty new range; strict order never forbids either.

## Boundaries and context

**REQ-line-diff-tail** (behavior): Any common-tail trimming applied before line
partitioning with zero context and function context off MUST remove only an
identical trailing suffix after a complete line boundary so retained prefixes
preserve original zero-based line coordinates and yield a valid partition over
the full inputs.

**REQ-line-diff-compact** (behavior): After algorithm selection in the Git line
profile, boundary compaction MUST shift ambiguous single-sided edit spans
across identical boundary lines to coalesce adjacent change groups and produce
a valid partition, preferring clean blank-line and outer-indentation boundaries
when the indent heuristic is enabled.

**REQ-line-diff-context** (behavior): Hunk extents MUST include up to the
selected number of preceding and following context lines, clamped to
both inputs' bounds, with unchanged text taken from the new side.

**REQ-line-diff-interhunk** (behavior): Ordinary non-ignorable edits MUST
join one hunk when their intervening unchanged line count is at most
twice the context plus inter-hunk context, preserving intervening
lines as context rather than added or removed lines.

**REQ-line-diff-function-context** (behavior): Function context MUST extend
hunks exactly as git's `--function-context`, including preceding
nonblank attached lines, stopping before the next function's trailing
blank separator, and joining edits reached by that expansion, with a
blank line containing only HT, LF, CR or ASCII space.

**REQ-line-diff-function-pattern** (behavior): Function-name selection MUST
accept git's default recognizer, a named built-in driver pattern, or
a supplied LF-separated list of basic or extended POSIX expressions
with optional case-insensitivity and `!` exclusion expressions,
requiring the last expression to be positive.

**REQ-line-diff-function-text** (behavior): Hunk function text MUST equal
git's backward old-side search, using the first capturing group when
present, otherwise the entire match, limited to 80 bytes and stripped
of trailing HT, LF, CR and ASCII space after truncation, preserving
trailing VT and FF.

> The default recognizer accepts a first byte that is an ASCII letter,
> `_` or `$`. Custom matching excludes terminal LF and its preceding
> CR. Built-in names and pattern data are specified with patch drivers.
> Patterns follow the C-locale POSIX regular-expression oracle rather
> than RE2 or PCRE syntax.

**REQ-line-diff-counts** (behavior): Added and removed counts MUST sum added
and removed line counts in the displayed edits, excluding context and
missing-newline markers, counting an incomplete final line as one.

**REQ-line-diff-empty** (behavior): Successful text comparison using the
supplied Git profile's built-in algorithms on equal inputs under its
comparison and suppression options MUST yield no hunks and zero displayed
counts; a valid nonminimal supplied partition need not yield an empty display.

**REQ-line-diff-supplied-partition** (invariant): A valid supplied matcher
answer MUST remain the basis of the selected profile's subsequent stages,
even on equal inputs, rather than being replaced by an undeclared
equal-input shortcut; explicitly selected suppression and context retain
their own effects on the derived display.

## Text and binary selection

**REQ-line-diff-classify** (behavior): A side without enabled text conversion
MUST first honor explicit force-text, then the path's `diff` attribute
or selected driver's explicit binary setting, then classify automatic
content above the size threshold as binary, then use a NUL within the
initial min(content size, 8000) bytes, otherwise text.

**REQ-line-diff-textconv-classify** (behavior): A side with enabled text
conversion MUST use the converted bytes as text without binary
classification of either its original or converted bytes, even when
the output contains NUL, subject to the comparison size limit.

**REQ-line-diff-attribute** (behavior): The `diff` attribute MUST mean text
when set, binary when unset, named-driver selection for a string,
and automatic for unspecified; an unknown name uses the default
driver, and an absent attribute provider supplies unspecified.

**REQ-line-diff-attribute-error** (behavior): A supplied attribute provider
unable to answer a needed request MUST fail comparison with attribute
rules unavailable carrying the path and cause.

**REQ-line-diff-threshold** (behavior): The resolved size threshold MUST
default to 536870912 bytes, with equality admitted to the NUL test
and zero classifying every nonempty automatic input as binary.

**REQ-line-diff-size-first** (invariant): Automatic classification MUST obtain
a blob's size before opening its content stream, or a worktree regular file's
size from its file metadata before inbound conversion, using that original size
for the threshold even if conversion would shrink or expand the content.

**REQ-line-diff-size-no-load** (invariant): Content classified binary solely
by its size MUST NOT be loaded for line comparison or binary notice
rendering, irrespective of whether the caller already supplied bytes.

**REQ-line-diff-binary-pair** (behavior): If either side is binary under the
preceding per-side rules, comparison MUST return a binary difference
with unavailable line counts, not zero counts masquerading as text.

**REQ-line-diff-comparison-limit** (behavior): The resolved comparison size
limit MUST default to 1072693248 bytes (1 GiB minus 1 MiB),
admitting equality and treating zero as permitting only empty sides.

**REQ-line-diff-comparison-size** (behavior): A required text comparison with
either side above the comparison size limit MUST fail with comparison
too large carrying the side, size and limit, including text forced by
an attribute, driver or explicit force-text selection, and
text-conversion output.

> The size shortcut does not override forced text or enabled textconv.
> Explicit binary-payload generation also needs content; it is a
> separate request. Git can skip its size test after a preceding stage
> loaded bytes. This contract's classification is independent of that
> incidental cache state. The threshold governs automatic comparison,
> not a blanket ban on every explicit request to read large content.
> At defaults, oversized automatic input is already binary at 512 MiB;
> forced text instead reaches the comparison limit. Git dies with
> "unable to generate diff" above that limit; this library returns
> comparison too large. A caller-selected limit is an extension to
> git's fixed bound, not a change to the automatic binary threshold.

## Read-only behavior

**REQ-line-diff-no-write** (invariant, refines REQ-operations-no-implicit): Line
comparison MUST alter no objects, references, files, index entries,
fingerprints or implicit caches.

**REQ-line-diff-events** (behavior): Line comparison MUST produce its hunks
and counts as result data, with no progress events or standard-stream
output of its own.

> Changing-operation guarantees are not applicable: comparison alters
> nothing. Program adapters and their messages follow patches.md;
> their external side effects belong to the caller's selected driver.

## How operations end

**REQ-line-diff-sequence-errors** (behavior): Line composition MUST retain
partition validation and size limit failures, mapping only a selected matcher
callback's execution failure to line algorithm failed with its original
cause while other callback roles retain their own failure context.

**REQ-line-diff-success** (behavior): Successful comparison MUST yield the
complete line or binary difference, including empty text differences.

**REQ-line-diff-outcomes** (behavior): Comparison MUST end in success,
invalid line options, invalid algorithm answer, line algorithm failed,
comparison too large,
attribute rules unavailable, unexpected object
type, cancelled, an error permitted by a required source read, or a
selected driver or conversion error specified in patches.md or
content conversions, including program refused, each only with its
defined cause.

**REQ-line-diff-type** (behavior): A required blob read yielding another
object type MUST fail as unexpected object type carrying its id,
expected type and actual type.

**REQ-line-diff-read-failure** (behavior): A failed required read MUST retain
its source error kind and object-id data, never become an empty input.

**REQ-line-diff-kinds** (behavior): Invalid line options, invalid algorithm
answer, line algorithm failed and comparison too large MUST be
distinguishable from each other and every inherited error kind.

**REQ-line-diff-option-data** (behavior): Invalid line options MUST carry
the offending option or pattern and its invalid value or syntax.

**REQ-line-diff-release** (behavior): Completion, failure or cancellation
MUST close all comparison-opened blob content streams and release
per-call driver resources.

## When success is owed

**REQ-line-diff-live** (behavior): Comparison MUST succeed when its options
are valid, required attributes and correctly typed reads succeed,
selected conversions and drivers succeed, its algorithm returns a
valid answer, every other required supplied function succeeds with a
valid answer, every required text comparison fits the comparison size
limit and cancellation remains unraised.

**REQ-line-diff-finite** (behavior): Comparison over finite inputs MUST end
after finitely many steps when required reads and supplied functions
end and invoked programs answer or cancellation stops them.

## Errors owed ahead of others

**REQ-line-diff-precedence** (behavior): Comparison MUST reject invalid
options first, then format-mismatched blob inputs, then
zero/invalid blob ids, then already-raised cancellation, before
opening blob content streams or invoking a driver.

**REQ-line-diff-cancel** (behavior): Cancellation observed during comparison
MUST stop it with cancelled before its next source or driver demand,
without returning a complete difference from partial work.

## Interoperation

**REQ-line-diff-native** (behavior): For text inputs accepted by native Git,
unified hunks formatted from any built-in algorithm's result MUST carry valid
hunk coordinates, exact original line bytes, accurate displayed counts, and
apply cleanly onto the old input via native `git apply` to reconstruct the
exact new input under exact identity with no ignorable-line suppression, while
matching native Git's empty-diff, whitespace-equivalence, suppression,
function-context, and function-heading semantics.

> The oracle verifies semantic patch interop by wrapping formatted hunks into a
> unified patch and applying it onto the old file with `git apply`, confirming
> exact byte reconstruction of the new file, alongside direct semantic parity
> checks against `git diff --no-index --no-color --no-ext-diff` for equal
> inputs, whitespace flags, `--ignore-blank-lines`, `--inter-hunk-context`,
> `--function-context`, repeated `-I`, repeated `--anchored`, and function
> heading selection. Native `--numstat` counts are separately specified in
> patches.md and can differ when function context pulls otherwise ignored blank
> edits into a hunk. Attribute cases use repository diffs.
> Anchor cases include repeated blocks with unique anchors, blank
> insertions whose boundaries shift, CRLF and incomplete final lines,
> two empty inputs, identical inputs, each empty side, and long common
> tails at zero context. Classification probes
> place NUL at byte offsets 7999 and 8000 and bracket a small threshold.
