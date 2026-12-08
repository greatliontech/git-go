# Searching content

Grep (`porcelain/grep`) composes [operations](../contracts/operations.md),
[object views](../object/views.md), [pathspecs](../trees/pathspec.md),
[the index](../worktree/index.md),
[file trees](../worktree/filesystem.md),
[rules](../worktree/rules.md), [patch drivers](../trees/patches.md)
and [submodules](../worktree/submodules.md), with
[regular expression engines](../contracts/regex.md) behind its pattern seam,
staying OS- and `gitdir`-free over tree objects, index snapshots, and
workspace sources (with optional `textconv` supplied via callback)
without requiring an assembled repository or worktree.
The native baseline is the pinned Git oracle in the C locale.
[Porcelain](compositions.md) supplies common option admission.

## Values

**grep source** (term): an ordered collection of tree roots, an index
snapshot, or a file tree with an optional tracking index and explicit
tracked, untracked and ignored selection; a repository-free file
tree supplies no-index searching.

**grep pattern** (term): fixed bytes, a regular expression in a named
engine dialect, or a supplied matcher, with explicit case and
word-boundary choices where applicable.

**pattern expression** (term): line predicates combined by NOT, AND,
OR and parentheses, with optional whole-expression inversion and
file-level all-match admission.

**pattern engine** (term): a supplied compiler yielding a matcher,
or a directly supplied matcher, with its declared subject context,
boolean and optional range capabilities and match semantics. A matcher
need not implement a pattern language.

**grep match** (term): a selected source line with source identity,
path,
line number, byte column, exact bytes, final-LF fact and matched
ranges, optionally accompanied by context and function-heading data.

**grep limits** (term): explicit file-byte, selected-line-count,
depth and worker bounds, with optional unlimited size and count and
finite request inputs, independent of renderer choices.

**invalid grep pattern** (term): the error kind caused by invalid
expression grammar or the engine-level invalid pattern cause, a
grep-specific refinement of invalid pattern carrying pattern, dialect,
origin and an error offset or explicit
absence of an offset when the engine supplies none.

**grep engine failed** (term): the error kind refining engine failed
with grep context, caused by an engine failed cause, including an
invalid answer with unordered, overlapping or out-of-line match ranges,
carrying engine identity and cause, with path and line
when matching source content and pattern origin when compiling.

**grep size exceeded** (term): the error kind caused by a selected
file's raw or text-converted byte count exceeding the supplied file
bound, carrying source, path, bound and observed count.

## Sources and bytes

**REQ-grep-inputs** (structural): Search MUST accept pure typed grep
options specifying its source, boolean pattern expression tree, pattern
dialect or engine, case-insensitivity and word-boundary options,
whole-expression inversion and file-level all-match flags, binary
handling mode, before and after context line counts, function-heading
and whole-function context options, only-matching range mode, quiet
short-circuit mode, optional subtree prefix, pathspecs, rules, diff
drivers, text-conversion choice, one `C` or `UTF-8` locale value shared
by the fixed-byte, POSIX and Perl-compatible engines, grep and regex
limits (file-byte, per-file match-count, directory-depth and worker
bounds), submodule resolver and availability, cancellation and optional
event sink as values.

**REQ-grep-tree** (behavior): Tree searching MUST visit regular and
executable blob entries recursively through object views and tree
pathspec selection, retaining each operand's identity and spelling,
omitting symbolic links and gitlinks except explicitly selected
submodule recursion.

**REQ-grep-index** (behavior): Cached searching MUST search stage-zero
regular or executable entries without intent-to-add, including skip
entries, omitting unmerged stages, symbolic links and gitlinks except
selected submodule recursion, without needing an index tree.

**REQ-grep-tracked** (behavior): Default tracked-file searching MUST
visit regular or executable tracked paths once, omit skip entries,
use stored stage-zero bytes for assume-unchanged entries, otherwise
read current regular-file bytes including intent-to-add and unmerged
paths, omitting missing or nonregular files without substituting an
index version.

**REQ-grep-file-selection** (behavior): Untracked selection MUST combine
tracked and untracked regular files without duplicate paths and
exclude ignored untracked files by the supplied standard ignore
rules unless no-exclude-standard is selected; no-index instead lists
regular files without tracking and applies standard ignore rules
only when exclude-standard is selected.

**REQ-grep-file-capabilities** (behavior): File searching MUST require
read-by-path and directory listing when enumeration is needed,
retaining file-tree confinement, final-link handling and capability
errors rather than following symbolic links as regular files.

**REQ-grep-raw** (invariant): Without text conversion, search MUST use
stored blob bytes for tree and cached sources and actual file bytes
for file reads, without clean/smudge, CRLF, encoding or ident
conversion from the checkout/check-in pipeline.

> Probe: text=auto eol=crlf stores needle/LF and leaves needle/CRLF
> in the file; tracked-file search returns CRLF while cached index
> search returns LF. With a clean filter changing WORK to STORED,
> tracked-file search finds WORK and cached index search finds STORED.
> Neither search invokes that filter. Assume-unchanged is native grep's
> explicit exception: tracked-file index enumeration selects the cached
> stage-zero blob for an assume-unchanged entry even when the working
> file on disk differs.

**REQ-grep-textconv** (behavior): Explicit textconv MUST compose the
selected diff driver's text conversion over that source's bytes,
search its complete output as text and retain conversion provenance,
original object id and converted line coordinates, using patch
driver permission, failure, cache and cleanup contracts.

**REQ-grep-attributes** (behavior): Diff-driver and attribute-dependent
pathspec queries MUST use supplied rule sets, with like-git assembly
selecting its ordinary worktree/index attribute context or explicit
attribute-source override, not silently taking attributes from the
tree operand's content merely because that tree is searched.

**REQ-grep-binary** (behavior): Automatic binary classification MUST
use the selected diff driver's explicit binary value when present,
otherwise detect NUL in the first min(size,8000) raw bytes, with
set diff selecting text, unset diff selecting binary and the binary
macro acting through its -diff expansion.

**REQ-grep-binary-mode** (behavior): Typed binary-handling options MUST
default to reporting file-level match presence and exact selected-line
counts while withholding line content, and additionally offer
skip-binary mode (treating binary files as nonmatching) and
binary-as-text mode (bypassing binary classification), with successful
enabled textconv bypassing the raw binary decision.

**REQ-grep-paths** (behavior): Search MUST compose pathspec selection
with optional subtree prefix scope when no positive pattern is given,
preserving exclusion and attribute rules and pruning only when the
pathspec contract permits it.

**REQ-grep-depth** (behavior): Maximum depth MUST count intervening
directory components below each literal pathspec prefix, with -1
unlimited and zero immediate files only, ignoring the depth bound when a
non-literal wildcard pattern matches through wildcard evaluation while
retaining it for exact/prefix matches and literal-mode matches of
wildcard-looking names, matching native pathspec evaluation.

**REQ-grep-submodules** (behavior): Selected recursion MUST compose
declaration checks, explicit active/available child selection and
resolver-based repository opening, searching the gitlink commit for
tree sources, the child's index for cached sources and its tracked
file source otherwise, reporting inactive or unavailable children
as skipped and propagating failures of required available children.

**REQ-grep-submodule-scope** (invariant): Recursive search MUST carry
the outer operand identity and complete submodule path prefix into
each result without fetching or populating a child implicitly.

## Patterns and expressions

**REQ-grep-engines** (structural): Search MUST supply fixed-byte and
Go-regexp implementations and accept supplied matchers and compilers
under the matching-provider contract, without a process-global registry.
POSIX BRE/ERE, native-libc and Perl-compatible providers are externally
selectable capabilities, not required shipped implementations.

**REQ-grep-construct** (structural): Boolean pattern expressions MUST be
directly constructible as typed expression trees of atom matchers over
[regular expression engines](../contracts/regex.md), `NOT`, `AND` and
`OR` nodes, whole-expression inversion and file-level all-match
selection without CLI expression flag grammars.

**REQ-grep-predicate-boolean** (structural): Boolean-only predicates MUST
support line and file selection and counting.

**REQ-grep-predicate-ranges** (structural): Ranges, word-boundary filtering
and match-derived columns MUST require the corresponding declared capabilities.

**REQ-grep-unavailable-ranges** (behavior): Results lacking ranges MUST mark
them unavailable rather than invent a match span.

**REQ-grep-fixed** (behavior): Fixed matching MUST find literal byte
substrings even when the bytes contain regex syntax or `\E`, folding
for ignore-case as REQ-regex-posix-case folds in the selected locale (ASCII
in C; single-code-point uppercase mapping equality in UTF-8, where
case-insensitive fixed-byte matching of `é` selects `É`), using ASCII
letters, digits and underscore as word bytes, with word mode requiring
non-word bytes or line boundaries at both match ends.

**REQ-grep-go-regexp** (behavior): Go-regexp matching MUST use Go's RE2
language and UTF-8 interpretation, including Unicode simple folding
when case-insensitive, with leftmost-longest mode enabled for
overall matches and byte offsets for returned ranges, rejecting
backreferences and lookaround.

**REQ-grep-word** (behavior): Word mode for every ready-made engine
MUST retain only nonempty occurrences bounded by line ends or bytes
other than ASCII letters, digits and underscore, checking only the
engine's selected match at each start, without retrying a shorter
alternative there; after rejection, advance one byte past its start
and then to the next position following a non-word byte, retrying
only before end of line and without treating that position as BOL.

**REQ-grep-dialect-selection** (behavior): Compatibility translation MUST
map `grep.patternType` (`fixed`, `basic`, `extended` and `perl`) to the
typed fixed-byte, POSIX BRE, POSIX ERE and Perl-compatible pattern
dialects, with `default` or an unset `grep.patternType` consulting
`grep.extendedRegexp` to choose POSIX ERE when true and POSIX BRE
otherwise, explicit caller-supplied typed dialects overriding
configuration, and the Go RE2 dialect selectable directly through the
typed programmatic options.

**REQ-grep-perl** (behavior): Selecting the Perl-compatible dialect MUST
delegate to the supplied Perl-compatible [regex](../contracts/regex.md)
provider with newline-delimited matching enabled, caller regex limits
forwarded unchanged (leaving unset (zero) fields to the provider's own
defaults), UTF-8 mode enabled when the effective locale is UTF-8, and
locale set to the effective locale, failing as capability unavailable when
no Perl-compatible provider is supplied and never interpreting Perl
patterns as Go RE2 syntax.

> The Go RE2 engine differs from the POSIX and Perl dialect engines.
> Probes: native POSIX BRE `'a+'` matches literal `a+`, and `'a\+'`
> matches `aa`; Go RE2 reverses those operator meanings. Native POSIX
> ERE `'(a)\1'` matches `aa`; Go RE2 refuses backreferences. Go's
> POSIX-style classes use its ASCII definitions and lack native
> collating/equivalence classes such as `'[[=a=]]'`, which a POSIX
> provider supplies. Go defaults to leftmost-first, whereas leftmost-longest mode
> here makes `'a|aa'` select `aa`, matching native POSIX ERE
> only-matching on `aa`. Native word-bounded POSIX ERE `'a|a-b'` on
> `a-bc` finds nothing because the longest alternative fails its right
> boundary without retrying a shorter alternative. Native C-locale POSIX
> ERE only-matching `'.'` on UTF-8 `é` yields two one-byte matches; Go
> RE2 yields one two-byte code-point match. Native C-locale case-insensitive
> POSIX ERE `'k'` does not match U+212A KELVIN SIGN; Go's Unicode simple
> folding does. Fixed matching uses its selected locale. A Perl provider
> admits lookahead such as `'a(?=b)'`, which Go RE2 refuses.

**REQ-grep-pattern-lines** (behavior): Multi-line pattern byte inputs MUST
split at LF into disjunctive line-predicate alternatives, preserving an
explicit empty line as matching every existing line, with an empty
pattern list contributing no predicate and no implicit standard-input or
host-file access by the matcher.

**REQ-grep-native-nul** (behavior): Under the native Git compatibility
profile, fixed-byte, POSIX BRE and POSIX ERE dialects MUST refuse a
NUL-containing pattern as invalid grep pattern, while the core
fixed-byte engine and a Perl-compatible provider accept explicit-length
NUL-containing patterns.

> Core fixed-byte matching extends native fixed-string matching for NUL
> patterns: native pattern compilation checks for NUL bytes and rejects
> them before selecting any non-PCRE backend, including fixed strings,
> so the native compatibility profile retains that refusal while the
> core fixed-byte engine accepts arbitrary byte sequences.

**REQ-grep-expression** (behavior): Expression-tree evaluation MUST
evaluate `NOT` before `AND` before `OR` when combining unparenthesized
clauses, evaluate each atom predicate against a single line, and apply
whole-expression inversion after evaluating the complete line expression
rather than negating individual atoms.

**REQ-grep-all-match** (behavior): All-match MUST admit a file only if
each operand along the top-level OR chain has a matching line,
collecting those hits before whole-expression inversion, allowing
different lines to satisfy different operands and retaining ordinary
selected-line evaluation within admitted files.

**REQ-grep-lines** (behavior): Search MUST split content at LF without
including LF in matching bytes, retain CR and other bytes, count
lines from one, treat a nonempty unterminated suffix as the final
line and create no extra line after a final LF or for empty content.

**REQ-grep-compatible-subjects** (structural): The public search
capabilities MUST expose ordered source enumeration, selected file bytes
and source provenance independently of line matching and rendering.

**REQ-grep-compatible-context** (structural): An explicitly selected exact
Git search composition MUST retain the
complete subject for native buffer look-ahead, line evaluation and
suffix rematching in their native order.

**REQ-grep-compatible-matches** (behavior): Exact Git search MUST reproduce
buffer look-ahead matching and resulting line coordinates, including its
final-buffer empty-line behavior, rather than apply the default per-line
exclusions.

**REQ-grep-compatible-mechanism** (structural): This composition MUST use
the same source and conversion capabilities and a supplied provider
with the necessary context; it is distinct from default line search.

**REQ-grep-compatible-errors** (behavior): Exact Git search MUST be able
to continue after a per-file load error where the profile does, retaining
each failure and all later matches in its structured result without
claiming the failed file was searched successfully. Default search
retains its terminal read-failure contract.

**REQ-grep-column** (behavior): Structured first-match column computation
MUST record one plus the least atom match start visited by full
expression evaluation, swapping positive and inverted column
accumulators under `NOT`, selecting the inverted accumulator when
whole-expression inversion is enabled, and recording column one when no
contributing atom matched.

**REQ-grep-ranges** (behavior): Only-matching data MUST contain the
leftmost nonempty nonoverlapping matches of the supplied atoms on
each selected line, breaking equal starts by longest extent then
pattern order, rematching the suffix after each nonempty occurrence
as a new subject with not-beginning-of-line set and without the consumed
prefix's lookbehind or word-boundary context, retaining the complete
selected line separately when its expression selects it without such a
range.

**REQ-grep-empty-range** (behavior): Native-compatible only-matching
enumeration MUST stop at its first selected zero-width occurrence,
emit no bytes for it and resume subsequent nonempty occurrences only
on a later line, preserving native's not-beginning-of-line rule after
consuming each nonempty occurrence within a line and the suffix subject
rule of REQ-grep-ranges.

> On `ab`, only-matching POSIX ERE `'\<[ab]'` yields `a` then `b`:
> not-beginning-of-line suppresses `^` at the suffix start, without
> restoring its lost word context.

## Limits, order and structured results

**REQ-grep-size** (behavior): A selected file exceeding the supplied
size bound MUST fail with grep size exceeded rather than disappear
from a successful complete search.

**REQ-grep-count-bound** (behavior): Maximum count MUST bound selected
lines per file after inversion, with -1 unlimited and zero selecting
nothing, retaining requested trailing context after the last retained
hit and reporting count-limited completion distinctly from exhaustion.

**REQ-grep-workers** (behavior): Worker selection MUST accept a
nonnegative bound, zero choosing the supplied execution environment's
automatic bound, without changing result order or leaving per-call
workers alive after return or stream release.

**REQ-grep-order** (behavior): Search MUST yield files in source order:
tree operands in caller order with depth-first stored tree-entry
order within each, index sources in index path order and enumerated
file sources in ascending byte order of the full path, as the index
orders paths, with each file's records in increasing line and byte
order,
independent of worker scheduling.

**REQ-grep-stream** (behavior): Search MUST deliver completed file
results in that order without requiring the entire search result
first, permitting per-file buffering for all-match, binary decisions,
context and conversion rather than emitting matches from a file
before its all-match admission is known.

**REQ-grep-context** (behavior): Before/after context MUST include the
requested numbers of surrounding lines, merge touching ranges and
emit each displayed line once, labeling matches, ordinary context
and function headings distinctly and retaining group boundaries.

**REQ-grep-function** (behavior): Function selection MUST use the
path's diff-driver funcname or xfuncname pattern and flags through
patch-driver data and line-difference function matching, with native
fallback recognizing a nonempty line beginning with an ASCII letter,
underscore or dollar when no function pattern exists.

**REQ-grep-function-context** (behavior): Typed function-context options
MUST offer preceding-function-heading attachment and whole-function
context matching native Git's range rules: function-heading mode
attaches the nearest preceding unshown function heading line, and
whole-function mode extends the group across the containing function
body together with immediately preceding contiguous nonblank comment
lines, stopping before the next function heading and its separating
blank-line run, while numeric before/after line context can extend that
range further.

**REQ-grep-file-result** (behavior): Structured file results MUST carry
source identity, root-relative and subtree-relative path bytes, binary
and textconv status, selected-line count, match presence, complete or
count-limited status, structured match/context/function-heading records
(with 1-based line numbers, 1-based byte columns, exact line bytes,
final-LF flags and nonoverlapping matched byte-offset ranges) and
context-group boundaries, with zero terminal formatting or delimiter
serialization.

**REQ-grep-quiet** (behavior): Quiet search MUST return true as soon
as one admitted file establishes the selected match condition and
false only after exhaustion, distinguishing short-circuit success
from an exhaustive result and releasing outstanding owned streams.

**REQ-grep-config** (behavior): Compatibility translation MUST translate
`grep.patternType`, `grep.extendedRegexp`, `grep.threads` and
`grep.fallbackToNoIndex` into pure typed grep options, with explicit
caller options taking precedence, `grep.patternType` `default` (or
unset) consulting `grep.extendedRegexp` to select POSIX ERE or POSIX
BRE, `grep.fallbackToNoIndex` enabling repository-free file-tree search
only when repository discovery finds no repository rather than
concealing a broken repository, and display-only `grep.*` and
`color.grep*` presentation keys ignored.

**REQ-grep-options** (behavior): Option admission MUST reject conflicting
source modes, index search combined with tree operands, untracked-file
search combined with recursive submodules, invalid numeric bounds and
missing pattern expressions as invalid porcelain options, with
repository-free file-tree search disabling submodule recursion.

> Results are pure structured data without terminal rendering or pager
> invocation. File-size bounds and caller-supplied engines extend Git's
> capabilities: native grep bounds per-file match counts without a
> file-byte bound, whereas this contract reports file-size bound excess
> rather than allocating unboundedly. Worker count selection changes
> neither file order nor within-file match order.

## Endings and ownership

**REQ-grep-readonly** (invariant): Search MUST change no repository,
index, file tree, history, fingerprints or operation state, retaining
only explicit textconv auxiliary effects under its driver contract
and creating no implicit persistent textconv cache.

**REQ-grep-outcomes** (behavior, refines REQ-porcelain-outcomes): Search MUST
specialize common endings as next result, complete end or quiet
answer, adding invalid grep pattern, grep engine failed, grep size
exceeded and the engines' pattern too costly only for their stated
causes, retaining required dependency errors with source and path
context.

**REQ-grep-read-errors** (behavior): Required reads failing outside
the specified missing-file omission MUST retain their dependency
error and yielded-prefix data without presenting a partial search
as a successful no-match or complete result.

> Native grep reports a read error when loading an object or file fails,
> or treats a failed text conversion as a non-match, while continuing to
> search remaining files. Default search here fails the stream instead,
> following the object-source and operation error contracts, while exact
> Git search retains per-file continuation under REQ-grep-compatible-errors.

**REQ-grep-precedence** (behavior, refines REQ-porcelain-precedence): Search
MUST apply common admission with source/option validation before
expression parsing and engine compilation, both before the common
initial cancellation check and subsequent source reads.

**REQ-grep-live** (behavior, refines REQ-porcelain-live): Search MUST yield its
selected results under common success conditions for source, rules,
engine and permitted driver operations with size and engine bounds
satisfied, including no matches as successful completion.

**REQ-grep-cancel** (behavior, refines REQ-porcelain-cancel): Search MUST retain
already-yielded results as a partial prefix in the common cancellation
report, checking between lines, stopping buffered delivery without
certifying exhaustion and releasing owned resources.

**REQ-grep-terminal** (invariant): A failed, exhausted or released
search MUST yield no later match, with release stopping and joining
owned workers and programs without closing caller-owned sources.

**REQ-grep-finite** (behavior, refines REQ-operations-ends): Each search request
MUST finish for finite input trees and content when source demands
and supplied functions finish or cancellation stops selected programs.

**REQ-grep-oracle** (behavior): With identical selected bytes, patterns,
rules and typed options, completed match sets, line numbers, columns,
ranges and context MUST equal the pinned Git oracle's grep output for the
fixed-byte, POSIX BRE and POSIX ERE dialects in the selected locale when
the pinned binary shows no Perl-compatible support under
REQ-conformance-pcre-composition's probe (ending refused otherwise),
excluding patterns whose linked-libc result is not a POSIX match and
searches where buffer look-ahead changes git's per-line answer, never
including a line after final LF, subject to size and engine bounds,
strict-read and inherited dependency differences, with UTF tests selecting
`C.UTF-8` under REQ-conformance-env-locale's exception for a test about the
locale in [conformance](../contracts/conformance.md).

> Oracles exercise fixed-byte, POSIX BRE and POSIX ERE dialects across
> index, tree and file-tree sources, CRLF, filters, binary attributes,
> boolean expression trees, context ranges, limits and worker counts. The
> Go RE2 engine is compared on patterns whose syntax and selected ranges
> agree with the requested native dialect. Supplied POSIX and Perl
> providers are checked against their declared dialects in direct provider
> substitution suites.
> The oracle's linked-libc matcher on `(.?)(.?)(.?)\3\2\1` can emit
> odd-length matches on `abcabc` or `bab`; the POSIX engine permits only
> even-length matches.
> Git's buffer look-ahead changes absolute anchors and lookbehind,
> and `^$` on `a\nb\n` can select phantom line 3; default line search
> matches existing lines separately, while exact-build search retains the
> selected buffer behavior.
> Resource exhaustion can differ across conforming engines because
> their documented work units differ; it is not a no-match result.
