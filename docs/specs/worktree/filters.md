# Content conversions

Stored blob bytes and file bytes meet at one conversion contract.
Attributes come from [rule sets](rules.md); options and drivers are
resolved values. The supplied Git conversion profile follows the pinned Git
oracle's conversion pipeline, including its exact stage ordering. Reading
raw [object content](../object/source.md) does not itself convert it.

## Terminology

**content conversion** (term): a pair of stream transformations for
one tree path: inbound from file bytes to stored bytes, and outbound
from stored bytes to file bytes, selected by attributes and options.

**filter driver** (term): a named pair of caller-supplied inbound and
outbound stream functions, either direction optionally absent, with
a required flag and invocation context supplied by the conversion.

**filter missing** (term): the error kind caused by a selected
required driver lacking the requested direction, or by an unconfigured
driver selected inbound without permission to pass it through.

**filter failed** (term): the error kind caused by an invoked driver
failing, including command failure, incomplete process output,
protocol failure, failure to deliver delayed content, or a second
conversion of a path already pending on the same process-driver
connection.

**encoding failure** (term): the error kind caused by an available
converter encountering invalid encoded input, a prohibited or missing BOM,
an unrepresentable output character, or a requested encoding round
trip not reproducing the original bytes.

**irreversible line endings** (term): the error kind caused by the
line-ending reversibility check finding a lost CRLF or lone-LF class
while the requested safety mode is reject.

**invalid conversion options** (term): the error kind caused by an
option outside its declared domain, a required native line-ending
choice not supplied, or a set or unset working-tree-encoding attribute
instead of an encoding name.

## Inputs, streams and order

**conversion pipeline** (term): an explicitly ordered sequence of supplied
stream transformations with resolved per-step context, independent of Git
attributes or its inbound/outbound ordering. An empty pipeline is identity.

**REQ-content-filter-pipeline** (structural): Callers MUST be able to construct and
invoke conversion pipelines directly, and supply them to candidate editing,
observation and materialization without configuration or Git attribute syntax.

**REQ-content-filter-pipeline-order** (behavior): An explicit pipeline MUST apply its
steps in the supplied order without inserting, removing or reordering steps
according to Git policy.

**REQ-content-filter-pipeline-contract** (invariant): Every pipeline MUST preserve the
stream completion, partial-output, cancellation, ownership and callback
contracts of conversion, with a supplied transformation's failure retaining
its cause and no implicit retry or fallback unless explicitly selected.

**REQ-content-filter-pipeline-context** (structural): A transformation MUST declare its
required context and any evidence supporting deterministic replay or cached
comparison, with unavailable evidence preventing such reuse rather than
inferring determinism from its name or callable identity.

**REQ-content-filter-pipeline-recovery** (invariant): Recovery requiring exact converted
bytes MUST retain those bytes or replay evidence sufficient under its recovery
contract, preserving the state-file contract's exact-byte retention for
external and caller conversions rather than rerunning them implicitly.

**REQ-content-filter-pipeline-evidence** (behavior): Conformance MUST exercise a
non-Git step order, empty identity pipeline, changed conversion context with
unchanged source bytes, terminal failure after partial output and early release.

**REQ-content-filter-resolved** (structural, refines REQ-host-core-resolved): Core
conversion MUST take resolved attributes, options and filter drivers
without consulting configuration, host environment or a process working
directory.

**REQ-content-filter-context** (structural): A conversion MUST admit the tree
path, direction, input content stream, selected attributes, options,
hash format for ident, cancellation signal and comparison-only flag,
with inbound additionally receiving the currently recorded content
when present and a renormalise flag, and outbound admitting optional
checkout reference name, treeish id and blob id.

**REQ-content-filter-streams** (structural): Both conversion directions MUST
accept input and deliver output as content streams, without requiring
the caller to provide a whole-content byte buffer.

**REQ-content-filter-chunk-independent** (invariant): Conversion output MUST be
independent of how either stream partitions bytes into requests,
including partitions inside CRLF, multibyte characters and markers.

**REQ-content-filter-inbound-order** (behavior): Git-profile inbound conversion MUST apply
the selected filter driver, working-tree decoding to UTF-8,
line-ending normalization, then ident collapse, in that order.

**REQ-content-filter-outbound-order** (behavior): Git-profile outbound conversion MUST apply
ident expansion, line-ending expansion, working-tree encoding, then
the selected filter driver, in that order.

**REQ-content-filter-identity** (behavior): In the Git profile, with no conversion attributes and no
conversion options, either direction MUST yield its input bytes
unchanged.

**REQ-content-filter-complete** (invariant): A conversion stream MUST report
successful end only after its input and every selected transformation
have ended successfully, including final driver status and checks.

**REQ-content-filter-failed-stream** (invariant): Output delivered before a
conversion failure MUST remain partial output, never a successful
conversion or permission to publish a replacement index entry.

**REQ-content-filter-release** (behavior): Releasing a conversion stream MUST
release input streams and per-invocation driver resources owned by
that conversion, without releasing caller-owned reusable driver state.

> Stream input and output do not promise constant internal memory or
> immediate output: binary statistics, ident's blob hash and optional
> fallback can depend on the entire content. Early release is not a
> successful end. An external driver can have its own side effects.

## Line-ending selection

**REQ-content-filter-options** (structural): Line-ending options MUST admit
autocrlf false, true or input; output LF, CRLF or supplied native;
and safety off, report or reject, defaulting to false, LF and off in
the core.

**REQ-content-filter-like-git-options** (behavior, refines REQ-config-core): Core
conversion accepts pure typed options with zero `git config` key
parsing; when compatibility translation maps native Git configuration into typed
conversion options, it MUST translate `core.autocrlf` as git boolean or
`input`, `core.eol` as `lf`, `crlf` or `native`, and `core.safecrlf` as
git boolean or `warn`, case-insensitively, using false, native and warn
when absent, with native taken from the selected platform's line-ending
convention and safety selected per operation.

**REQ-content-filter-like-git-safety** (behavior): When compatibility translation maps
`core.safecrlf`, it MUST supply safety off for status and other
comparison-only operations except diff, and for renormalise; otherwise
off for `core.safecrlf=false`, report for `warn`, and, for true, report
for diff or reject for every object-writing inbound conversion.

**REQ-content-filter-like-git-invalid-eol** (behavior): An unrecognised
`core.eol` value MUST select the native default, as git does, rather
than become invalid conversion options.

**REQ-content-filter-text-selection** (behavior): The `text` state MUST select
forced text when set, disabled conversion when unset, automatic
classification for value `auto`, forced text with LF output for value
`input`, and unresolved selection for unspecified or any other value.

**REQ-content-filter-legacy-crlf** (behavior): An unresolved `text` selection MUST
fall back to the `crlf` attribute using the same state interpretation.

**REQ-content-filter-eol-selection** (behavior): Unless conversion is disabled by
an unset text selection, `eol=lf` or `eol=crlf` MUST select that output
style, preserving automatic classification if already selected and
otherwise selecting forced text.

**REQ-content-filter-eol-other** (behavior): Other `eol` states and values MUST
leave the line-ending selection unchanged.

**REQ-content-filter-autocrlf** (behavior): A selection still unresolved after
attributes MUST become disabled for autocrlf false, automatic with
CRLF output for true, or automatic with LF output for input.

**REQ-content-filter-output-default** (behavior): Forced or automatic text without
an attribute-selected output style MUST use CRLF for autocrlf true,
LF for autocrlf input, otherwise the resolved output option.

> `-text` defeats `eol`; an explicit `eol` defeats autocrlf's output
> choice. `core.eol` alone does not activate conversion. `text=input`
> and `crlf=auto` are accepted by native Git alongside the primary
> `text=auto` and `eol=` spellings.

## Line-ending bytes and checks

**REQ-content-filter-statistics** (behavior): Automatic classification MUST scan
the whole content at the line-ending step, counting CRLF pairs, lone
CR, lone LF, NUL, printable and nonprintable bytes; CR and LF count
only as line endings, DEL and controls below 32 are nonprintable
except BS, HT, ESC and FF, all other bytes are printable, and a final
SUB byte is removed from the nonprintable count.

**REQ-content-filter-binary** (behavior): Automatic classification MUST treat
content as binary exactly when it has a lone CR, any NUL, or a
nonprintable count greater than the printable count divided by 128
with the quotient rounded down.

**REQ-content-filter-inbound-eol** (behavior): Enabled inbound normalization MUST
replace each CRLF by LF and preserve all other bytes, except when
automatic classification finds binary content or recorded CRLF
preservation applies.

**REQ-content-filter-recorded-crlf** (behavior): Automatic inbound normalization
without renormalise MUST preserve CRLF when the supplied currently
recorded content is nonbinary by these statistics and contains CRLF.

**REQ-content-filter-renormalise** (behavior): Inbound renormalise MUST disable
only the recorded-CRLF preservation exception, retaining automatic
binary detection and every other selected conversion.

**REQ-content-filter-outbound-eol** (behavior): Outbound CRLF expansion MUST
replace each lone LF by CRLF, preserving existing CRLF and other
bytes, except that automatic classification leaves the whole content
unchanged if it is binary or already contains any CRLF.

**REQ-content-filter-outbound-lf** (behavior): Disabled conversion or LF output
MUST leave outbound line-ending bytes unchanged, including any CRLF
already stored.

**REQ-content-filter-safety-check** (behavior): Requested inbound line-ending
safety checking MUST simulate normalization and the selected outbound
line-ending conversion on the line-ending step's input statistics,
reporting lost CRLF if the original has CRLF and the result has none,
otherwise lost lone LF if the original has lone LF and the result has
none, and otherwise no loss, using the safety mode supplied for this
operation rather than independently consulting `core.safecrlf`.

**REQ-content-filter-safety-skips** (behavior): Disabled line-ending conversion,
empty content or content classified binary under automatic conversion
MUST produce no line-ending loss finding.

**REQ-content-filter-safety-data** (behavior): A requested safety check MUST
return its finding as data with the path, selected output style and
before-and-after line-ending statistics.

**REQ-content-filter-safety-reject** (behavior): A loss finding in reject mode
MUST fail conversion with irreversible line endings rather than
permit successful output.

**REQ-content-filter-safety-report** (behavior): A loss finding in report mode
MUST leave the selected byte conversion effective without failing it.

> This is git's line-ending check, not proof that arbitrary filters
> are invertible. Conversion's binary test is not diff's first-8000-byte
> NUL test: a NUL after byte 8000 still prevents automatic conversion.
> A previously recorded nonbinary CRLF file remains clean under
> `text=auto`; forced text normalizes it. LF output does not rewrite
> historical stored CRLF during checkout.

## Working-tree encoding

**REQ-content-filter-codec-provider** (structural): Conversion MUST accept a supplied
encoding converter with declared names, aliases, directions, byte-order
behavior and mapping semantics, independently of the library's shipped
codec set.

**REQ-content-filter-codec-substitution** (behavior): The selected converter MUST
be used consistently for decoding, encoding and round-trip checks, with
its original failures retained and an unavailable selected mapping
reported as capability unavailable before conversion output is accepted.

**REQ-content-filter-codec-lifecycle** (structural): A converter MUST follow the
architecture callback contract with borrowed input, caller-selected
encoding and direction, cancellation and streaming output whose release
ends library-owned conversion activity.

**REQ-content-filter-encoding-selection** (behavior): A nonempty string-valued
`working-tree-encoding` MUST select that codec, with unspecified,
empty or a UTF-8 alias selecting no encoding transformation.

**REQ-content-filter-encoding-boolean** (behavior): A set or unset
`working-tree-encoding` MUST fail as invalid conversion options.

**REQ-content-filter-codecs** (behavior): UTF-8, UTF-16 and UTF-32 conversions in
all their accepted spellings MUST map bytes exactly as the pinned
oracle for the same direction and output byte-order choice.

**REQ-content-filter-codec-names** (structural): The encoding converter MUST state
its accepted names and aliases by direction, including UTF-8, UTF-16,
UTF-16LE, UTF-16BE, UTF-16LE-BOM, UTF-32, UTF-32LE and UTF-32BE in both
directions and UTF-16BE-BOM outbound.

**REQ-content-filter-codec-tables** (structural): For every other shipped encoding,
the library MUST identify its codec tables and list in conformance,
per codec, the inputs whose mapping or acceptance differs from the
oracle's iconv.

**REQ-content-filter-encoding-inbound** (behavior): Inbound encoding conversion
MUST decode the declared file encoding into UTF-8 without replacing
invalid sequences or silently discarding unrepresentable content.

**REQ-content-filter-encoding-outbound** (behavior): Outbound encoding conversion
MUST encode UTF-8 into the declared file encoding without replacement
or silent loss of unrepresentable characters.

**REQ-content-filter-encoding-empty** (behavior): Encoding conversion of empty
content MUST yield empty content without requiring or generating a BOM.

**REQ-content-filter-bom-required** (behavior): Nonempty inbound UTF-16 or UTF-32
content MUST begin with that encoding's little- or big-endian BOM,
which selects the input byte order and is consumed by decoding.

**REQ-content-filter-bom-prohibited** (behavior): Nonempty inbound UTF-16LE,
UTF-16BE, UTF-32LE or UTF-32BE content beginning with either byte
order's BOM for that width MUST fail with encoding failure.

**REQ-content-filter-bom-output** (behavior): Nonempty outbound UTF-16 and UTF-32
content MUST carry a BOM for the converter's stated output byte order,
with like-git selecting the oracle platform's byte order.

**REQ-content-filter-bom-explicit** (behavior): Explicit LE or BE output MUST use
that order without an added BOM, except UTF-16LE-BOM and UTF-16BE-BOM
which add the matching BOM.

**REQ-content-filter-bom-alias-input** (behavior): Inbound UTF-16LE-BOM MUST
decode as the oracle's UTF-16 codec, without the attribute-level
required-BOM check applied to the exact UTF-16 spelling.

**REQ-content-filter-encoding-error** (behavior): Decoding, encoding or BOM
validation failure by an available selected converter MUST fail
conversion with encoding failure, including in comparison-only mode;
absence of a converter or supported mapping is capability unavailable
under REQ-content-filter-codec-substitution.

**REQ-content-filter-roundtrip-option** (behavior, refines REQ-config-core): When
compatibility translation maps `core.checkRoundtripEncoding` into typed
conversion options, it MUST select round-trip checking by the first
case-insensitive occurrence of the codec name in
`core.checkRoundtripEncoding`, requiring string ends, commas or
whitespace at both boundaries, defaulting to `SHIFT-JIS` and without
equating distinct aliases.

**REQ-content-filter-roundtrip** (behavior): Inbound conversion for a codec
selected for round-trip checking MUST compare the re-encoded UTF-8
result, before line-ending and ident changes, with the original input
to the encoding step, failing with encoding failure on any byte
difference or failed re-encoding.

> Codec availability and BOM output order are stated inputs to
> conformance: native Git uses its platform's iconv. Re-encoding a
> big-endian UTF-16 file on an oracle choosing little-endian output
> demonstrates a round-trip mismatch when UTF-16 is explicitly checked.
> Strict encoding failures here also apply to comparisons and outbound
> conversion. Git can print an encoding error and continue with the
> unconverted bytes in those paths; this is a deliberate divergence.
> Requested round-trip checking also applies in comparison-only mode
> here, where native Git checks it only when writing objects.
>
> The oracle uses glibc iconv; the selected non-Unicode tables can
> differ. For example, a WHATWG/CP932-based SHIFT-JIS table maps byte 5C
> to U+005C and 7E to U+007E, where glibc maps them to U+00A5 and
> U+203E, and accepts 87 40 as U+2460, which glibc SHIFT-JIS rejects.
> These differences belong in the conformance list. An encoding the
> library does not ship can be supplied through the converter seam; a
> missing selected provider is capability unavailable.

## Ident markers

**REQ-content-filter-ident-selection** (behavior): Ident conversion MUST be
enabled only by the set state of `ident`, not by a string value.

**REQ-content-filter-ident-inbound** (behavior): Inbound ident scanning MUST
replace `$Id:` through the next `$` with `$Id$` exactly when no LF
lies between them, accepting any payload width including zero and
leaving unclosed or multiline markers unchanged.

**REQ-content-filter-ident-id** (behavior): Outbound ident expansion MUST use the
blob object id computed from the complete original stored bytes in
the supplied hash format, before any outbound transformation.

**REQ-content-filter-ident-outbound** (behavior): Outbound ident scanning MUST
replace `$Id$` and eligible single-line `$Id:...$` with `$Id: `,
the full lowercase blob id and ` $`.

**REQ-content-filter-ident-eligible** (behavior): A colon marker MUST be eligible
outbound exactly when its next dollar occurs before any LF and its
payload has no ASCII space except possibly the first payload byte
and the byte immediately before that closing dollar.

**REQ-content-filter-ident-scan** (behavior): Ident scanning MUST proceed
left-to-right without rescanning replacement bytes, consuming a
replaced marker's closing dollar, and otherwise resuming after the
opening dollar, using git's case-sensitive `Id` spelling.

> No fixed hexadecimal payload width is required. `$Id:abc$`,
> `$Id: abc $`, `$Id:$` and `$Id:  $` expand. `$Id: a b $` and
> `$Id: abc  $` remain unchanged outbound but collapse inbound.
> The next dollar closes the marker even if followed by more text.
> Tabs and CR are not LF or ASCII space for these tests. Hashing uses
> 40 hexadecimal digits for SHA-1 and 64 for SHA-256.

## Drivers and permission

**REQ-content-filter-driver-selection** (behavior): A string-valued `filter`
attribute MUST select a driver by exact name, while set, unset and
unspecified states select none.

**REQ-content-filter-driver-context** (behavior): An invoked driver MUST receive
the path, direction, content stream and comparison-only flag, with
inbound also receiving the supplied currently recorded content or
explicit absence and the renormalise flag, and outbound receiving the
supplied checkout reference name, treeish id and blob id, each optional.

**REQ-content-filter-driver-required** (behavior): A required selected driver
without the requested direction MUST fail with filter missing.

**REQ-content-filter-driver-unconfigured-in** (behavior): An unconfigured driver
selected inbound MUST fail with filter missing unless the caller
explicitly permits missing-driver passthrough.

**REQ-content-filter-driver-absent-direction** (behavior): An optional configured
driver lacking the requested direction, or an unconfigured driver
selected outbound, MUST leave bytes unchanged at the driver step.

**REQ-content-filter-driver-failure** (behavior): An invoked driver failure MUST
fail conversion with filter failed unless the driver is optional and
the caller explicitly permits failed-driver passthrough.

**REQ-content-filter-driver-passthrough** (behavior): Permitted missing or failed
driver passthrough MUST use exactly the bytes entering that driver
step, discarding partial driver output and retaining other conversions.

**REQ-content-filter-driver-failure-data** (behavior): Permitted failed-driver
passthrough MUST retain the failure as result data rather than hide it.

**REQ-content-filter-programs** (behavior, refines REQ-host-program-refused): A
like-git filter step that would run a configured program without
program permission MUST fail with program refused, irrespective of
required or optional status and passthrough options.

**REQ-content-filter-functions** (behavior, refines REQ-host-own-function): A
caller-supplied driver function MUST be invoked without consulting
program permission.

**REQ-content-filter-skip-program** (behavior, refines REQ-host-skip-explicit): A
program step the caller explicitly asks to skip MUST leave its input
bytes unchanged without starting the program.

**REQ-content-filter-command-config** (behavior, refines REQ-config-core): When
compatibility translation maps `filter.<name>.clean`, `.smudge`, `.process` and
`.required` into typed filter drivers, required MUST default to false
and a present process setting suppress single commands even when its
value is empty, which leaves both directions absent; an empty clean or
smudge command counts as an absent direction.

**REQ-content-filter-single-command** (behavior): A single-command driver MUST
feed its input to the command's standard input and obtain its result
from standard output, using git's shell-command interpretation and
shell-quoted root-relative path substitution for `%f`.

**REQ-content-filter-command-ending** (behavior): Single-command success MUST
require complete input delivery, complete output receipt and a zero
exit status, with failure retaining exit or invocation cause as data.

> Missing optional inbound drivers and failed optional drivers are
> deliberate divergences from git's default passthrough. Git-compatible
> porcelain exposes both passthrough choices explicitly. A required
> driver never acquires optional fallback. Program refusal is its own
> kind, not a driver failure that fallback can conceal.

## Long-running process wire contract

**REQ-content-filter-process-packets** (wire): Process communication MUST encode
each data packet with four ASCII hexadecimal digits counting those
digits and its payload, at most 65520 bytes in total, and encode each
flush as `0000`, preserving content payload bytes without line decoding.

**REQ-content-filter-process-handshake** (wire): A process driver MUST use git's
pkt-line handshake with `git-filter-client`, `git-filter-server`,
version 2, and negotiated `clean`, `smudge` and optional `delay`
capabilities, as the pinned long-running process protocol specifies.

**REQ-content-filter-process-request** (wire): Each clean or smudge request MUST
send LF-terminated `command=<direction>` and `pathname=<path>`
pkt-lines, followed by supplied checkout metadata as `ref=<name>`,
`treeish=<hex-id>` and `blob=<hex-id>` pkt-lines in that order, omitting
absent fields, then any `can-delay=1` packet, a flush, the complete
content in data pkt-lines and a second flush, before consuming the
response.

**REQ-content-filter-process-response** (wire): Process success MUST require a
flushed initial status list reporting success, a flushed content
section, and a flushed final status list that is empty or reports
success, accepting empty content as successful output.

**REQ-content-filter-process-status-fields** (wire): Status-list interpretation
MUST use the last `status=` field, ignoring unknown keys and retaining
the preceding success status when the final list supplies none.

**REQ-content-filter-process-status** (behavior): An `error` or `abort` status,
including after partial output, MUST fail that invocation, with
`abort` for clean or smudge disabling that capability for the remaining
connection without restarting the process, `abort` for
`list_available_blobs` terminating and discarding the process, and
`error` alone leaving the process running but, for
`list_available_blobs`, stopping polling of that connection and failing
every delayed invocation still pending on it with filter failed.

**REQ-content-filter-process-broken** (behavior): A dead process or invalid
protocol exchange MUST fail its invocation and discard that process
connection, permitting a fresh handshake for a later invocation.

**REQ-content-filter-process-capability** (behavior): A process lacking the
requested negotiated capability MUST act as an absent driver direction
without falling back to a configured single clean or smudge command.

**REQ-content-filter-delay** (wire): A delay-capable smudge invocation offered
`can-delay=1` MUST accept flushed `status=delayed` as pending content,
using `list_available_blobs` and subsequent empty-content smudge
requests for reported paths to obtain the eventual output.

**REQ-content-filter-delay-concurrent** (structural): A delay-capable driver
connection MUST admit multiple concurrent conversions with pending paths,
without requiring one delayed stream to finish before submitting
another path.

**REQ-content-filter-delay-routing** (invariant): Available-blob paths and their
retrieved content MUST complete only the corresponding pending
conversion streams on the same connection, independently of submission
or availability order.

**REQ-content-filter-delay-unexpected** (behavior): A listed available path with
no pending conversion on that connection MUST be reported as filter
failed for that path, with cause `was not delayed earlier`, while
other listed paths proceed and the enclosing operation fails at its
end.

**REQ-content-filter-delay-duplicate** (behavior): A second conversion of a path
already pending on a process-driver connection MUST fail with filter
failed at the driver step, before anything for that conversion is sent
to the process, leaving the existing pending conversion unchanged.

**REQ-content-filter-delay-finish** (behavior): A pending delayed invocation MUST
fail with filter failed if the process reports an empty available
list before returning that path's content, rather than succeed with
empty or original bytes unless optional failure passthrough was chosen.

**REQ-content-filter-delay-list** (wire): Successful available-blob replies MUST
consist of `pathname=` packets terminated by a flush, then a flushed
success status list, with an empty pathname list ending availability
polling.

> Delay is internal to the supplied like-git driver pair. Conversion's
> caller still receives a stream with a final success or failure, not
> a third successful form representing a file still unavailable.

## Comparison and integration

**REQ-content-filter-comparison** (invariant, refines REQ-index-fingerprint-use):
Comparison-only inbound conversion MUST produce the same stored bytes
as ordinary inbound conversion for the same content, recorded content,
attributes, options and driver answers.

**REQ-content-filter-comparison-writes** (invariant): Comparison-only conversion
MUST itself perform no storage writes and pass the comparison-only
flag to drivers; a caller-supplied driver's own writes are the caller's.

**REQ-content-filter-apply-add** (invariant): Adding regular file content to an
[index](index.md) MUST use inbound conversion before storing the blob.

**REQ-content-filter-apply-checkout** (invariant): Checkout MUST use outbound
conversion when writing regular file content.

**REQ-content-filter-apply-export** (invariant): Export MUST use outbound conversion
for regular file bytes under the rules and options explicitly supplied
to it.

**REQ-content-filter-apply-status** (invariant, refines REQ-index-fingerprint-use):
Status MUST use comparison-only inbound conversion whenever its
index-to-file comparison reads regular file content.

**REQ-content-filter-apply-diff** (invariant): A [comparison](../trees/compare.md)
involving worktree regular files MUST apply comparison-only inbound
conversion to those files before comparing their stored-form content.

**REQ-content-filter-nonregular** (invariant): Blob-to-file content conversions
MUST NOT transform symbolic link targets, directory entries or
submodule ids as if they were regular file content.

> In-process payload filters can compute a stored pointer in
> comparison-only mode without publishing a payload. Caller-supplied
> functions and external programs control their own side effects;
> conversion's no-write promise does not assert control over them.

## How operations end

**REQ-content-filter-success** (behavior): Successful completed conversion MUST
yield exactly the bytes prescribed by the selected transformations,
with requested safety findings and any permitted fallback records.

**REQ-content-filter-outcomes** (behavior): Conversion and requests to its stream
MUST end in success, outside root, invalid conversion options,
attribute rules unavailable, filter missing, filter failed,
program refused, encoding failure, irreversible line endings,
cancelled, or an inherited input-stream or blob-hashing error, each
only with its defined cause.

**REQ-content-filter-kinds** (behavior): The error kinds defined here MUST each
be distinguishable from every other library error kind.

**REQ-content-filter-error-data** (behavior): A conversion error MUST carry the
subject path and direction, plus the driver name and underlying cause
for filter failures, codec and failing conversion or check for encoding
failures, offending option or pending-path conflict for invalid
conversion options, or safety finding for irreversible line endings.

**REQ-content-filter-source-error** (behavior): Failure of the input content
stream MUST preserve its error kind and data rather than become a
successful filter fallback.

## When success is owed

**REQ-content-filter-live** (behavior): Conversion MUST succeed when its path and
options are valid, required attributes are available, input reads and
hashing succeed, enabled codecs accept the bytes, selected drivers
complete successfully or qualify for explicit fallback, required
checks pass or are report-only, and cancellation remains unraised.

**REQ-content-filter-finite** (behavior): Conversion of finite input MUST end
after finitely many steps when input demands and invoked drivers end,
including delivery of every accepted delayed response.

## Errors owed ahead of others

**REQ-content-filter-precedence** (behavior): Conversion MUST reject a non-tree
path first, then invalid supplied options, then already-raised
cancellation before reading content or invoking a driver.

**REQ-content-filter-step-precedence** (behavior): After admission, conversion
MUST report the first failing selected transformation in its specified
directional order, without invoking later driver steps after failure.

**REQ-content-filter-cancel-request** (behavior): A stream request begun with its
cancellation signal raised MUST fail with cancelled before making
another input or driver demand.

## Interoperation

**REQ-content-filter-native** (behavior): For the Git profile, with equivalent attributes, recorded
content, codecs, platform output style and successful drivers,
conversion bytes MUST equal the pinned Git oracle's `add` followed by
`cat-file blob :<path>` inbound and forced `checkout -- <path>`
outbound, apart from the explicitly specified strict error policies.

**REQ-content-filter-native-eol** (behavior): Line-ending classifications and
selected text attributes MUST agree with the pinned Git oracle's `ls-files --eol`
and `check-attr text eol working-tree-encoding ident filter` for the
same index and file bytes.

> Conformance includes optional missing and failed drivers on both
> sides of each deliberate divergence, safecrlf errors, a recorded CRLF
> blob, renormalisation, BOM errors, encoding round trips and ident
> markers containing spaces, newlines and nested dollar bytes.
