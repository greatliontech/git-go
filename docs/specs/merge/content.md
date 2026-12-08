# Merging one file's content

A Git-profile content merge consumes bytes, not paths to host files. It shares
[line identities and algorithms](../trees/lines.md) with comparison.
[Tree merging](trees.md) supplies object content and binds the result
as an unpersisted blob in the merged tree graph.
Configuration translation follows
[configuration](../repository/configuration.md); attributes follow
[rules](../worktree/rules.md). The native baseline is the pinned Git oracle.

## Terminology

**content merge** (term): the supplied Git composition merging three present byte sequences, base,
ours and theirs, into bytes with explicit conflict and settlement data.
Empty content is a sequence; absence belongs to tree merging.

**merge region** (term): a portion of the combined base-to-side edits,
with zero-based, half-open line ranges in base, ours and theirs,
classified unchanged, changed only on one side, changed equally on
both, or conflicting; empty ranges denote insertion boundaries.

**invalid merge options** (term): the error kind caused by an unknown
merge mode, profile, built-in choice or classification, an invalid
rename score, negative size bound or depth, nonpositive marker size,
inconsistent inner flag and depth, duplicate configured-driver names,
a missing required built-in driver, a selected configured driver
lacking its command, an invalid base-label abbreviation length, or an
option value outside its stated domain.

**invalid seam answer** (term): the error kind caused by a merge
combination policy, resolver, presenter, selector or driver returning an answer outside
its specified domain or containment rules, carrying the seam role;
this includes invalid diff lines, a path settlement outside its group
or failing tree-state or target checks, an unavailable driver choice,
and invalid driver conflict ranges or clean-status claims.

**merge favor** (term): the resolved value none, ours or theirs,
default none, applied to text conflicts by the ready-made region
resolver and to binary and symbolic-link conflicts independently of
the region resolver. Union is a resolver and driver choice, not a
favor value.

**driver result too large** (term): the error kind caused by merged
bytes exceeding the supplied finite nonnegative result-byte bound.

**merge seam failed** (term): the error kind caused by a resolver,
presenter, selector or driver reporting failure, including a command
that cannot start or terminates with status above 128; a reported
cancellation retains cancelled instead.

## Inputs and results

**REQ-merge-content-profile-scope** (structural): The line, grouping, refinement,
binary, favor and marker rules below MUST apply to the supplied Git
content composition rather than restrict independently supplied
combination, resolution or presentation policies.

**REQ-merge-content-analysis-separation** (structural): The Git content composition
MUST expose its analysis and accepted resolution data before rendering,
with assembly and return of the final chosen representation belonging to
the separately selected presentation composition;
drivers and resolvers producing bytes can supply opaque resolved or tentative
content with provenance without exposing an internal analysis they do
not provide.

**REQ-merge-content-inputs** (structural, refines REQ-config-core): Content merging
MUST take base, ours and theirs bytes, path, resolved attributes and
options, algorithm, resolver, presenter, named drivers, selector,
result-byte bound, inner flag, depth and cancellation as explicit
inputs, without consulting ambient configuration or a global registry.

**REQ-merge-content-context** (structural): Each supplied seam MUST receive its
relevant content or regions, path, inner flag, depth and cancellation,
with driver selection also receiving resolved attributes and the
provided driver names.

**REQ-merge-content-values** (structural): Content options MUST admit the four
line algorithms or a supplied algorithm, line whitespace identities,
indent heuristic, automatic/text/binary classification, size threshold,
merge/diff3/zdiff3 presentation, marker size, three byte labels and
the tree or standalone-file profile, plus merge favor.

**REQ-merge-content-defaults** (behavior): Defaults MUST be histogram, exact line
identity, indent heuristic off, automatic classification, threshold
1072693248 bytes, standalone-file profile, favor-based resolver, merge
presentation, marker size seven, favor none and unspecified merge
attribute.

**REQ-merge-content-depth** (invariant): The inner flag MUST be true exactly when
the nonnegative recursion depth is greater than zero.

> The caller supplies labels and the finite result bound. An empty
> label means no label, not a request to discover one from the host.
> The tree profile uses the same pipeline with whitespace-only conflict
> coalescing. Their three-way diff-script combination rules are supplied
> policies; another analysis policy need not reproduce Git's region
> classification or refinement.

**REQ-merge-content-result** (behavior): Successful merging MUST return complete
bytes, clean or conflicted status, unresolved conflicts with ranges in
the result and all three inputs, and all settlement records.

**REQ-merge-content-status** (invariant): Presentation MUST NOT change whether a
region is unresolved, even when its rendering contains no markers.

**REQ-merge-content-settlements** (behavior): Every automatically settled changed
region MUST be reported with its input and result ranges and the
mechanism, resolver or driver identity that settled it, including
one-sided edits, equal edits, binary selections and clean driver output.

**REQ-merge-content-count** (behavior): The conflict count MUST equal the number
of unresolved result regions after refinement and resolution, without
the command-line exit-status cap of 127.

## Text regions

**REQ-merge-content-lines** (behavior): Text merging MUST use diff-line splitting,
original byte retention and whitespace identity from line differences,
without applying patch context, blank-line suppression, function
context or comparison's zero-context common-tail shortcut.

**REQ-merge-content-algorithm** (behavior): Each needed difference MUST use the
selected algorithm followed by old-side then new-side boundary
compaction, including the selected indent heuristic.

> This merge profile explicitly selects line tokenization, identity and
> compaction over sequence edits. Compaction is a step of this composition,
> not an implicit mutation of a directly requested matcher's raw answer.

**REQ-merge-content-algorithm-validation** (invariant): Every supplied algorithm
answer MUST satisfy all line-difference range validations before use,
with invalid algorithm answer and line algorithm failed retaining their
defined causes and data.

**REQ-merge-content-regions** (behavior): Combining the two base-to-side scripts
under the supplied Git policy MUST classify and bound regions for the selected
line identities as follows: strictly separated base edits (where the earlier
edit's base end precedes the later edit's base start) commute as one-sided
changes; touching or overlapping base edits combine, settling once when both
sides replace the same single base span with equal postimage line counts and
pairwise identity-equal postimage lines, and otherwise forming a conflict
spanning the bounding union of all connected touching or overlapping base
extents with each side's postimage extended by any leading or trailing base
lines covered only by the opposite side.

**REQ-merge-content-append** (behavior): Connected sequences of touching or
overlapping base edits across the two sides MUST coalesce into a single
conflicting region whose base, ours and theirs ranges cover the full
connected component without overlapping neighboring regions.

**REQ-merge-content-unchanged-script** (behavior): If the base-to-ours script is
empty the text result MUST be theirs verbatim, otherwise if the
base-to-theirs script is empty it is ours verbatim.

**REQ-merge-content-copy-spelling** (behavior): Outside selected changes the text
result MUST use ours' original bytes, retaining the selected side's
bytes inside one-sided changes and ours' spelling for equal edits.

**REQ-merge-content-refinement** (behavior): Merge-style conflicts with nonempty
postimages MUST be refined by comparing those postimages with the
selected algorithm and compaction, removing equal portions and
retaining their original containing base extent as provenance.

**REQ-merge-content-profile** (behavior): Merge-style conflict coalescing MUST
merge adjacent conflicts separated only by whitespace-only lines in the tree
profile and separated only by lines containing no Unicode letter or digit in
the standalone-file profile.

**REQ-merge-content-diff3-regions** (behavior): Diff3 and zdiff3 MUST emit
combined conflict regions without merge-style internal refinement or gap
coalescing, with zdiff3 alone trimming identity-equal lines from the two
postimages' common prefix and suffix while retaining the untrimmed base
extent.

> The compatibility composition selects these analysis rules from its
> requested style before analysis. Rendering an existing merge result in
> another style does not retroactively change its conflicts.

> Tree merging keeps punctuation-only separators between distinct conflicts
> visible, while standalone-file merging coalesces adjacent conflicts across
> non-alphanumeric separator lines. Four punctuation-only lines between
> conflicts therefore produce two tree-profile conflicts and one
> standalone-file conflict. Refined merge-style conflicts can share a base
> provenance envelope; their postimage and result ranges remain exact.

## Resolving and presenting

**REQ-merge-content-favor** (behavior): The text driver's default region resolver
MUST apply merge favor to each refined conflicting region, declining
for none or settling with the selected side's lines for ours or
theirs, leaving nonconflicting regions unchanged and recording the
resolver and favor as the settlement mechanism; a caller-supplied
resolver replaces this resolver, with no separate favor settlement
before or after its answer.

**REQ-merge-content-inner-favor** (behavior): An inner merge MUST use favor none
regardless of its supplied favor value.

**REQ-merge-content-resolver** (structural): The region resolver MUST receive the
conflicting region and its three original versions and return decline
or a settlement consisting only of diff lines, including new lines.

**REQ-merge-content-resolver-scope** (invariant): An accepted settlement MUST
replace only that region's result, without altering another region,
its inputs, its conflict status or its provenance.

**REQ-merge-content-ready-resolvers** (behavior): Ready-made ours, theirs and
union MUST respectively be the favor-based resolver with favor ours,
that same resolver with favor theirs, or a resolver settling with ours
followed by theirs, leaving nonconflicting regions untouched.

**REQ-merge-content-union-newline** (wire): Union MUST terminate an incomplete
last line of its ours portion before appending theirs, using the
region's marker line-ending rule, while preserving theirs' final-LF
fact and adding no separator when the ours portion is empty.

**REQ-merge-content-inner-resolvers** (behavior): Ready-made ours and theirs MUST
decline in an inner merge, with union retaining its ordinary behavior.

**REQ-merge-content-presenter** (structural): A presenter MUST receive each
unresolved region, its original versions and presentation values and
return only diff lines to occupy that region in the result.

**REQ-merge-content-line-answer** (behavior): A resolver or presenter answer
containing an empty line value, a line with bytes after its first LF,
an incomplete line before the end of its answer, or an incomplete
final line followed by later nonempty result output MUST fail with
invalid seam answer with resolver or presenter role respectively,
naming the seam, region and invalid line.

**REQ-merge-content-markers** (wire): Merge presentation MUST emit a line of
`<` repeated marker-size times with the ours label, ours' region,
a line of `=` repeated that many times, theirs' region and a line
of `>` repeated that many times with the theirs label, adding one
space before each nonempty label and none before an empty label.

**REQ-merge-content-base-marker** (wire): Diff3 and zdiff3 presentation MUST insert
between ours and the separator a line of `|` repeated marker-size
times with the base label, followed by the base region.

**REQ-merge-content-marker-eol** (wire): Marker line endings MUST use CRLF
when every determinate line-ending observation among ours' preceding or first
line, theirs' preceding or first line and base's first line ends with CRLF
and at least one observation is determinate, and LF otherwise; an incomplete
final line inspects its predecessor when available.

**REQ-merge-content-final-newline** (wire): Each nonempty conflict portion lacking
a terminal LF MUST acquire the marker line ending before the next
marker, while bytes outside rendered conflicts keep their final-LF
facts and no patch-style missing-newline notice is emitted.

## Driver selection and containment

**REQ-merge-content-drivers** (structural): The supplied driver set MUST contain
ready-made text, binary and union drivers and admit named caller
functions, with git-compatible named lookup preferring a supplied
configured driver over a same-named built-in.

**REQ-merge-content-selection** (behavior): The ready-made selector MUST use text
for a set `merge` attribute, binary for an unset attribute, the
configured default or text for unspecified, and named lookup for a
string, falling back to text for an unknown name.

> In attribute terminology `-merge` is unset, `merge` is set, and no
> assignment is unspecified. `merge=binary` and `merge=union` are named
> lookups. The `binary` macro supplies `-merge`. An unknown explicit
> name does not fall through to merge.default in the native selector.

**REQ-merge-content-selector-check** (behavior): A selector answer outside the
provided set MUST fail as invalid seam answer with selector role
before invocation.

**REQ-merge-content-attribute-error** (behavior): A required attribute query that
fails MUST retain attribute rules unavailable with path and cause,
without selecting a fallback driver.

**REQ-merge-content-binary-decision** (behavior): Before the built-in text or
union line engine runs, content MUST select binary if any input exceeds
the supplied threshold or 1072693248 bytes, or classification is binary,
or automatic classification finds NUL in the initial min(size, 8000)
bytes of any input; explicit text bypasses only the NUL test.

> The NUL window is line comparison's rule. Merge uses the `merge`
> attribute, not `diff`, and its own threshold rather than
> core.bigFileThreshold. Native merge=text still performs the NUL
> test; explicit text classification here is a separate caller value.
> A custom whole-file driver precedes this built-in-engine decision.

**REQ-merge-content-binary** (behavior): The binary driver MUST return the base
cleanly for an inner merge, ours cleanly for outer favor ours, theirs
cleanly for outer favor theirs, and otherwise ours with a whole-file
conflict, using merge favor independently of the region resolver.

**REQ-merge-content-text-driver** (behavior): The text driver MUST perform the
text pipeline with the supplied resolver and presenter after its
binary decision admits text.

**REQ-merge-content-union-driver** (behavior): The union driver MUST perform the
text pipeline with union resolution after its binary decision admits
text, including in inner merges, overriding favor for that driver and
using favor none for its binary fallback.

**REQ-merge-content-driver-contract** (structural): A driver MUST receive the three
contents and resolved context and return merged bytes and clean status,
optionally with conflict ranges, without receiving object-store or tree
mutation authority from this operation.

**REQ-merge-content-driver-trust** (behavior): A clean driver result MUST be
accepted as settled by that driver without inspecting the bytes for
markers or rechecking the driver's content semantics.

**REQ-merge-content-driver-conflicts** (behavior): A conflicted driver result
without ranges MUST yield one whole-file conflict spanning each input
and its entire result, even when one or more are empty.

**REQ-merge-content-driver-ranges** (behavior): Supplied driver ranges MUST be
validated against diff-line counts and ordered disjoint result extents,
requiring no conflicts for clean status and at least one for conflicted
status, with violations failing as invalid seam answer with driver
role, including out-of-bounds, crossing or overlapping result ranges.

**REQ-merge-content-bound** (invariant): Every accepted merged result MUST fit
the caller's result-byte bound, checked before returning bytes or
constructing a result blob, with excess failing as driver result too
large carrying the bound, observed size and selected driver.

**REQ-merge-content-recursive-driver** (behavior): In an inner merge a selected
driver with a recursive substitute MUST be replaced once by lookup
of that name using the same provided set and unknown-name fallback,
without recursively following substitute declarations.

## Like-git assembly and command drivers

**REQ-merge-content-config** (behavior, refines REQ-config-core): Core content merging
MUST accept pure typed option values without `git config` key names,
with compatibility translation mapping `merge.default`,
`merge.<name>.name`, `.driver` and `.recursive`, and
`merge.conflictStyle` into the selector, named drivers, substitute names
and merge/diff3/zdiff3 values using native name matching, configuration
ordering and typed-error origins.

**REQ-merge-content-command-missing** (behavior): Selection of a configured
driver lacking `.driver`, after inner substitution, MUST fail as
invalid merge options carrying its name, even when that name shadows
a built-in, before permission checks or command invocation.

**REQ-merge-content-algorithm-config** (behavior): Compatibility translation MUST
apply `diff.algorithm` when emulating a UI merge, retain histogram for
basic tree merging and myers for native merge-file assembly, and let an
explicit algorithm choice override those defaults.

**REQ-merge-content-marker-attribute** (behavior): compatibility and attribute
translation MUST map a `conflict-marker-size` attribute parsed in the C locale
as a base-10 signed 32-bit two's-complement integer — skipping leading ASCII
whitespace (`SP`, `HT`, `LF`, `VT`, `FF`, `CR`), accepting an optional `+` or
`-` sign followed by one or more ASCII decimal digits (`0`-`9`) with no
trailing bytes, within `[-2147483648, 2147483647]` — into the typed marker-size
option when positive, using seven for missing, nonpositive or invalid values
and reporting invalid numeric syntax, trailing bytes or 32-bit signed integer
overflow/underflow (while silently substituting seven for in-range zero or
negative integers) as a notice with its path and value.

**REQ-merge-content-command-permission** (behavior, refines
REQ-host-program-refused): An enabled configured command without
program permission MUST fail with program refused before starting it,
carrying program, merge role and path.

**REQ-merge-content-command-skip** (behavior, refines REQ-host-skip-explicit): An
explicitly skipped command step MUST use the binary driver's
unfavored result, base cleanly for an inner merge or ours conflicted
for an outer merge, and report that skip without starting the command.

**REQ-merge-content-own-function** (behavior, refines REQ-host-own-function): A
caller-supplied function MUST run without consulting program permission.

**REQ-merge-content-command-files** (behavior): A command driver MUST receive
three private temporary files holding base, ours and theirs, run the
configured shell command, and take the resulting bytes from the ours
file rather than standard output.

**REQ-merge-content-command-placeholders** (wire): Command expansion MUST replace
`%O`, `%A`, `%B` with those temporary filenames, `%L` with effective
decimal marker size, `%P` with shell-quoted path, `%S`, `%X`, `%Y`
with shell-quoted base, ours and theirs labels, and `%%` with `%`,
retaining unknown percent sequences as git does.

**REQ-merge-content-command-status** (behavior): A completed command MUST report
clean on exit zero, conflicted on exit 1 through 128 inclusive, and
merge seam failed for a higher status or invocation failure, with
exit status and program identity retained as data.

**REQ-merge-content-command-output** (behavior): Program stdout and stderr MUST
reach only the supplied event sink as program-message events carrying
driver, path and bytes, never become merged content implicitly.

**REQ-merge-content-cleanup** (behavior): Every ending MUST release owned
resources, stop and join per-call programs and remove temporary files,
with failed temporary-file cleanup reported as storage failure naming
retained paths and the cleanup cause.

## How merging ends

**REQ-merge-content-no-write** (invariant, refines REQ-operations-no-implicit): Content
merging MUST alter no library storage, with command temporary files
and the explicitly selected program's own effects the only auxiliary
effects; returned bytes are values, not published objects.

**REQ-merge-content-outcomes** (behavior): Content merging MUST end in its complete
result, invalid merge options, invalid algorithm answer, line algorithm
failed, invalid seam answer, driver result too large,
merge seam failed, attribute rules unavailable, program refused,
storage failure or cancelled, each only with its defined cause.

**REQ-merge-content-error-data** (behavior): A merge option or seam failure MUST
carry the offending value or answer, violated rule, path, seam role
and underlying cause where present, distinguishable by error kind
without parsing diagnostic text.

**REQ-merge-content-live** (behavior): Content merging MUST succeed when options
are valid, attributes answer, all selected seams return valid answers,
the result fits its bound, permitted command execution and cleanup
succeed and cancellation stays unraised, including conflicted success.

**REQ-merge-content-finite** (behavior): Content merging MUST end after finitely
many steps for finite inputs when supplied functions return and
programs and storage answer or cancellation stops them.

**REQ-merge-content-precedence** (behavior): Invalid merge options MUST be refused
before cancellation, attribute queries or seam invocation when
detectable from the initial inputs, followed by already-raised
cancellation before any further work; a missing configured command
is refused when its driver is selected.

**REQ-merge-content-cancel** (behavior): Cancellation observed during merging
MUST stop before the next non-cleanup demand, returning cancelled
without a partial result unless cleanup itself fails.

## Interoperation

**REQ-merge-content-native-file** (behavior): A bounded standalone-file merge
with built-in algorithms, resolvers and presenters MUST match native Git
merge-file on unambiguous clean merges, favor and union clean settlement,
conflict marker syntax, label and marker-size formatting and uncapped
conflict counts on unambiguous isolated conflicts (where native exit status
caps at 127), while conflict boundaries, gap-dependent union or favor output,
conflict counts and marker or union line endings follow the region, refinement
and line-ending contracts above.

**REQ-merge-content-native-tree** (behavior): The tree profile's bounded built-in
text, binary and union merges MUST match native Git's low-level merge on
unambiguous clean merges, whitespace identities, binary and union fallbacks,
marker-size attributes and inner-merge favor suppression, while conflict
boundaries, gap-dependent union or favor output, conflict counts and marker or
union line endings follow the tree-profile region, refinement and line-ending
contracts above.

> File oracle: `git merge-file -p --diff-algorithm=<algorithm>` with
> `--diff3` or `--zdiff3`, `--ours`, `--theirs` or `--union`,
> `--marker-size=<n>` and three `-L` arguments in ours/base/theirs
> order, followed by files in that same order. Set the algorithm
> explicitly when checking this operation's histogram default.
> Whitespace and tree-profile options use merge-tree's `-X` oracle.
> Binary fallback follows merge-tree; merge-file instead refuses NUL
> content. Supplied functions, explicit force-text and smaller size
> bounds extend the native surface and have no byte-identity promise.
> Program denial, explicit skipping, bounded results and checked seam
> answers are deliberate containment differences from native commands.
> A command that cannot start is merge seam failed here; git's
> low-level driver treats its invocation status -1 as a conflict
> because it is at most 128, normally retaining ours' temporary file.
> A selected configured driver without a command is invalid merge
> options here; git dies with `custom merge driver <name> lacks
> command line.`, even when the name shadows a built-in.
