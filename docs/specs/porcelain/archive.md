# Archive

Pure tree (with optional originating commit) tar and zip
streaming (`transport/archive`) lives in Tier 1 over a destination byte
stream and narrow entry-filter and blob-transform callbacks, while Tier 3
(`porcelain/archive`) supplies [attributes](../worktree/rules.md)
(`export-ignore`, `export-subst`), outbound [content conversions](../worktree/filters.md),
`archive.*` configuration translation, and `host` tar command filters. The baseline
is the pinned Git oracle. Tar bytes and archive metadata are contract; compression
identity has the qualification below. No index, worktree or file-tree
adapter is needed to write an archive.

## Terms and inputs

**archive tree** (term): the logical set of archive entries emitted from a
tree object (plus any caller-supplied virtual/extra entries) into a tar or
zip stream writer.

**invalid archive options** (term): the error kind caused by an unknown
format, invalid compression level or mode mask, an unrepresentable
timestamp, missing tree-only timestamp, or an unsupported command-filter
request; its data names the option and offending value.

**archive entry sequence** (term): ordered archive records with names, kinds,
metadata and content streams written to a tar or zip encoder, allowing
repeated names and file/descendant combinations when the native archive
profile is selected.

**native archive profile** (term): explicit selection of native Git archive
entry admission, ordering, content-conversion decisions and optional configured
tar filtering, with resolved settings and program permission. It is distinct
from the default confined export and does not imply safe extraction.

**archive filter failed** (term): the error kind caused by an admitted
configured archive filter failing to start, consume its required input, finish
successfully or deliver its output, carrying filter identity, phase, original
cause and delivered-output count.

**archive path conflict** (term): the error kind caused under the default
confined-export profile by an emitted archive path appearing more than once or
colliding with or lying beneath a regular file, symbolic link, directory, or
gitlink path, carrying all conflicting archive paths and causes.

**REQ-archive-inputs** (structural, refines REQ-config-core): Archive generation MUST
take a tree object with optional originating commit, an
object reader, a destination byte stream, typed archive format, prefix,
timestamp, tar mode-mask and compression-level options, path selection,
attribute sources, conversion functions, an optional `export-subst`
format-expansion callback with finite placeholder and expansion byte
bounds, caller-supplied reference inventory, typed added entries and
cancellation as typed values.

**REQ-archive-export** (structural): Default archive
generation MUST stream entries directly from the tree object into the tar
or zip writer while enforcing path-safety admission, outbound content
conversion and entry ordering rules, writing no index, no file tree
and no operation record.

**REQ-archive-capabilities** (structural): Archive generation MUST operate directly
over a tree object, an object reader and the destination byte stream without
modelling the tar/zip output stream as a file tree.

> Archive generation emits each directory before its entries and the entries
> in Git's tree order, a directory emitted when it holds an entry whether or
> not that entry is then `export-ignore`d, matching `git archive`'s order.

**REQ-archive-properties** (behavior): Tar and zip archive encoders MUST
preserve symbolic links, executable bits, distinct case and Unicode
spellings, and byte path names subject to archive format length bounds.

**REQ-archive-metadata** (behavior): Metadata resolution MUST use an empty
prefix by default, the commit's committer time when a commit is given,
an explicit timestamp otherwise, and an explicit timestamp override
in preference to either, without reading the process clock.

**REQ-archive-tree-only** (behavior): A tree-only archive MUST omit commit
comments and leave `export-subst` markers unchanged, with compatibility
supplying the current time from its configured clock when no explicit
tree-only time was selected.

**REQ-archive-prefix** (behavior): Prefixing MUST concatenate the supplied
prefix and selected root-relative name exactly, emitting the native
leading directory entry when the prefix ends in `/`, subject to the
selected profile's admission as all other emitted names.

**REQ-archive-safety** (invariant): Archive
under the default confined-export profile MUST check every selected output
path, added entry and prefix for path safety and archive format
representability, and check the whole emitted path set for duplicate paths or
a path lying beneath a regular file or symlink path, before delivering archive
bytes to the destination byte stream.

> Native `git archive` emits a duplicate added path twice and admits an
> added path `f/g` beside a regular file `f`; under the default confined
> export profile each is an occupied-path conflict refused before any
> byte is written, a listed divergence, since a file tree holds a set of
> paths and cannot hold both `f` as a file and `f/g` beneath it.

**REQ-archive-order** (behavior): Archive MUST emit selected tree entries
in git's recursive tree order, retain native directory queuing and
export-ignore pruning, and append added entries in supplied order.

**REQ-archive-submodules** (behavior): A submodule entry MUST become an
empty directory entry ending in `/`, without reading its commit or
descending into a submodule repository.

## Attributes and additional content

**REQ-archive-rules** (behavior): Attribute assembly MUST select in-tree
rules from the archived tree by default, with only explicitly supplied
local and external rule sources participating under rule-set precedence.

**REQ-archive-worktree-rules** (behavior): Explicit worktree-attributes
selection MUST substitute supplied file-tree rules with native index
fallback for in-tree rules, without implicitly consulting a worktree
or changing which content tree is archived.

**REQ-archive-ignore** (behavior): The set state of export-ignore MUST
omit a selected entry, and for a directory prune its descendants,
while unset, unspecified and string-valued states do not omit it.

**REQ-archive-convert** (behavior): Under the default profile, every emitted regular file MUST undergo
the selected outbound conversions before export-subst expansion,
with symbolic links and submodule entries excluded from conversion.

**REQ-archive-substitute** (behavior): With an originating commit object
and set `export-subst`, expansion MUST scan converted regular-file bytes
without rescanning replacement bytes: each closed `$Format:<spec>$`
marker within the per-placeholder byte bound passes the commit and spec to
the optional caller-supplied format-expansion callback when provided and
leaves `$Format:<spec>$` literal when no format-expansion callback is
provided, preserving all other and unclosed bytes verbatim, enforcing
the per-placeholder and total expansion size bounds, and propagating
callback errors.

**REQ-archive-reference-scope** (invariant): Any reference-consulting
format-expansion callback supplied for `export-subst` MUST receive and
use only the caller-supplied reference inventory, with an empty
inventory revealing no reference name irrespective of other repository
references.

**REQ-archive-format-expander** (structural): Format expansion for
`$Format:<spec>$` MUST be an optional narrow callback seam accepting the
originating commit object, extracted `<spec>` bytes, caller-supplied
reference inventory and cancellation, without archive generation
depending on commit display-formatting grammars, mailmap, notes or
terminal formatting packages.

**REQ-archive-extra-file** (behavior): Each typed added entry MUST carry
explicit archive path bytes, file mode, content bytes and an explicit
choice of whether the archive's prefix option applies to its path,
without opening or reading arbitrary host filesystem paths inside
archive generation.

**REQ-archive-extra-virtual** (behavior): An unprefixed virtual added entry
MUST preserve its exact supplied archive path unaffected by the archive
prefix option and default its file mode to regular `100644` when
omitted, without parsing quoted-path or colon-delimited CLI strings.

**REQ-archive-extra-bytes** (behavior): Added entries MUST bypass tree
attribute conversion and export substitution, using their supplied
bytes and the archive's timestamp as native added files do.

## Tar bytes

**REQ-archive-tar-mode** (wire): Tar permissions MUST be 0666 for regular
files and 0777 for executable files, directories and gitlinks, masked
by the supplied tar mask defaulting to 0002, while symlinks use 0777
without that mask.

**REQ-archive-tar-header** (wire): Tar headers MUST reproduce git's
512-byte ustar blocks, including zero uid/gid and device fields,
`root` owner and group, `ustar` magic, version `00`, native octal
field widths and termination, type flags, zero-filled unused bytes
and checksum computed with the checksum field treated as spaces.

**REQ-archive-tar-path** (wire): Tar names MUST use the native 100-byte
name and 155-byte prefix split when possible, otherwise a preceding
pax `path` record and `<object-id>.data` placeholder, with long link
targets using `linkpath` and `see <object-id>.paxheader`.

**REQ-archive-tar-pax** (wire): Per-entry pax headers MUST use
`<object-id>.paxheader`, mode 0666, and decimal self-counting
`<length> <key>=<value>\n` records in native path, linkpath, size order,
using a size record above octal 77777777777 and zero in that ordinary
size field, including the synthetic ids native added entries use.

**REQ-archive-tar-global** (wire): A commit archive MUST begin with the
native `pax_global_header` carrying `comment=<full-commit-id>`, with
a global mtime record also present when time exceeds octal
77777777777 and ordinary times clamped to that maximum; tree-only
archives emit the global header only when extended time needs it.

**REQ-archive-tar-padding** (wire): Tar MUST zero-pad every header payload
to 512 bytes and terminate with git's zero-block padding to 10240-byte
records, including an additional record when needed for two end blocks.

**REQ-archive-tar-identity** (wire): Uncompressed tar MUST be byte-identical
to the pinned Git oracle's archive output for the same admitted entries, attributes,
conversion results, prefix, timestamp, mask and substitution context,
apart from the explicit reference restriction and conversion rule below.

## Zip bytes and compression

**REQ-archive-zip-headers** (wire): Zip MUST emit standard little-endian local
and central headers with CRC32, content sizes, offsets, the UTF-8 language
encoding flag for valid non-ASCII UTF-8 names (clearing it for invalid UTF-8
names), and store-versus-DEFLATE selection that stores directories, empty files
and symlink targets while applying the configured DEFLATE level to non-empty
regular files.

**REQ-archive-zip-metadata** (wire): Zip MUST carry valid MS-DOS timestamps
computed in the supplied explicit timezone (clamped to valid MS-DOS year bounds
at two-second resolution without consulting host TZ) together with `0x5455`
extended modification timestamp extra fields holding the low 32 Unix timestamp
bits with mtime flag one.

**REQ-archive-zip-modes** (wire): Zip external attributes and Unix creator
metadata MUST preserve POSIX file types and permission bits for directories and
gitlinks (including MS-DOS directory bit `0x10`), regular files (`0644`),
executable files (`0755`) and symlinks (`0120777`), independently of tar's
mask, so standard ZIP extractors reconstruct entry types and executable bits.

**REQ-archive-zip-streaming** (wire): Zip regular entries MUST stream with
standard data descriptors carrying CRC32 and compressed and uncompressed sizes
under bounded memory without buffering whole large regular blobs in memory,
enforcing exact declared byte length and cancellation.

**REQ-archive-zip64** (wire): Zip64 MUST emit standard ZIP64 sentinel fields,
extra fields, data descriptors and end-of-central-directory and locator records
whenever entry sizes, central-directory sizes or offsets, or entry counts
exceed 32-bit or 16-bit ZIP limits.

**REQ-archive-zip-comment** (wire): Zip completion MUST append the central
directory and end records with the full commit id as archive comment when
supplied, and an empty comment for a tree-only archive.

**REQ-archive-compression** (behavior): Compressed archives MUST preserve
uncompressed entry bytes and metadata and use the selected compression
level, without promising identical compressed bytes across compressor
implementations or versions.

> Native byte fixtures use the pinned Git oracle linked with the oracle's
> pinned compressor, the same compressor pin used for binary patches. Zip
> uses raw DEFLATE; binary patches use a zlib-wrapped stream (RFC 1950). This fixture permits byte comparisons
> under identical settings, not a general compressed-byte guarantee.
> Compression-dependent sizes, offsets and the decision to store a
> nonshrinking buffered file can differ with the compressor.

**REQ-archive-config** (behavior, refines REQ-config-core): Compatibility translation
MUST translate tar.umask, including `user` from an explicitly supplied
process-mask value, and applicable conversion and archive options,
without running `tar.<format>.command` programs.

**REQ-archive-command-refusal** (behavior): Selecting a configured archive
command filter under the default profile MUST fail as invalid archive options rather than run
it or silently produce another format.

> Remote archive is porcelain over transport and its served view; this
> export operation neither contacts a server nor broadens the supplied
> reference inventory. Archive streams directly to the destination byte stream.

## Native entry and filter profile

**REQ-archive-sequence-encoder** (structural): The library MUST expose tar and zip
entry-sequence encoders independently of repository or worktree assembly, reusing the specified
header, metadata, padding, compression and completion contracts for both routes
without requiring duplicate names to be collapsed into one namespace entry.

**REQ-archive-native-inputs** (structural): Native generation MUST accept the same
explicit tree, source, metadata, selection, attributes, conversions and reference
context, with an entry-sequence sink, resolved big-file threshold and optional
format-filter choice, without requiring command syntax or configuration lookup.

**REQ-archive-native-entries** (behavior): Native generation MUST preserve Git's
selected entry order, prefix concatenation, added-entry order and repeated names,
including a file and a descendant name in the same stream, applying native
archive-name encoding admission rather than export's whole-namespace uniqueness
or protected-path rules, without interpreting output names as host paths.

**REQ-archive-native-authority** (invariant): Native entry encoding MUST grant no
additional authority to read host files, traverse source links or expose
references, with added-file bytes supplied explicitly and remote archive
retaining its source authorization and forbidden-option checks.

**REQ-archive-native-conversion** (behavior): Native generation MUST use raw blob
streaming for a regular blob whose size exceeds the resolved big-file threshold
when export-subst is not set, as native Git does, and otherwise use the ordinary
converted-content path, retaining this selected omission of outbound conversion
as profile provenance rather than silently applying it to default export.

**REQ-archive-native-filter-config** (behavior): Native format translation MUST
resolve tar.<format>.command as an optional tar-stream filter and
tar.<format>.remote as its remote availability, retaining the configured command
as supplied data and requiring both an offered format and explicit program
permission before a remote request can select its execution.

**REQ-archive-native-filter** (wire): An admitted external tar filter MUST receive
the uncompressed tar stream on stdin through the supplied shell execution
adapter, using the configured command with ` -N` appended when compression
level N is nonnegative, its stdout delivered to the selected byte destination
and its stderr routed to the supplied event/output destination, with the native
`git archive gzip` command value selecting the in-process gzip form instead.

**REQ-archive-native-filter-permission** (behavior): An external filter without
program permission MUST fail as program refused before starting it or delivering
output, with unavailable execution capability reported as capability unavailable
and no fallback to another format after refusal or failure.

**REQ-archive-native-filter-completion** (invariant): Filtered output MUST count as
complete only after tar generation, required input delivery, output consumption
and successful process completion, with failure retaining archive filter failed
or the more specific source, output or cancellation cause and every delivered
byte remaining a partial prefix rather than a completed representation.

**REQ-archive-native-filter-lifetime** (invariant): Generation and release MUST
cancel and join all owned filter activity and release streams before returning,
without closing borrowed destinations or promising rollback of independent
effects performed by the explicitly selected program.

**REQ-archive-native-guarantee** (invariant): Native generation MUST give streaming
output with local option and capability preflight and subsequent per-entry
admission, retaining partial output on a later source, encoding or filter
failure rather than claiming default export's whole-output admission guarantee.

**REQ-archive-profile-record** (behavior): Archive results MUST retain the selected
profile, filter identity when present, delivered bytes and completed/current
entry ordinals as well as names, so repeated names cannot collapse distinct
entry outcomes into one path result.

**REQ-archive-native-evidence** (behavior): Conformance MUST compare native tar
entry sequences with Git for duplicate names, file/descendant combinations and
prefix admission, verify configured filter selection, permission, nonzero exit,
partial output and cancellation, and distinguish native large-blob conversion
omission from the default converting export under the same source inputs.

## Endings and guarantees

**REQ-archive-no-temporary** (invariant): Archive generation MUST create no
temporary files and write no repository state, delivering bytes only
through its owned stream or caller-supplied output destination.

**REQ-archive-stream-guarantee** (invariant):
Default archive MUST give preflight refusal before any output for option, path and
representability checks and then an entry-by-entry streaming guarantee over the supplied
destination byte stream, each emitted
entry one streaming step with its own preflight admission, a stop on source, conversion,
compression, output failure or cancellation leaving the bytes
delivered so far and never claiming atomic publication of an external
byte destination.

**REQ-archive-failure-data** (behavior): Failure after byte delivery MUST
report the emitted count and completed and current entries, never
append a success trailer or claim the partial bytes form a valid
archive.

**REQ-archive-endings** (behavior): Generation and stream requests MUST end
in bytes, successful completion, invalid archive options, archive filter failed,
program refused, storage
failure, unsafe path, not representable, archive path conflict for a path
given twice or beneath a path given as a file or link, cancelled, or
an error of a required object, rule, conversion, pathspec or export
operation, each only with its defined cause and retained dependency
data.

**REQ-archive-output-error** (behavior): A compressor or supplied byte
destination failure MUST end generation as a storage or destination write
failure, with REQ-archive-failure-data's data.

**REQ-archive-option-error** (behavior): Options meeting the invalid archive
options cause MUST fail before reads or output, followed by supplied
object-id format and absent-id checks, then already-raised cancellation.

**REQ-archive-cancel** (behavior): Observed cancellation MUST stop before
the next non-cleanup source or output request, retaining partial-output
data and leaving no owned program or temporary resource running.

**REQ-archive-release** (behavior): Releasing or ending generation MUST
release owned source streams and compressor state, without closing a
caller-owned destination unless ownership was explicitly transferred.

**REQ-archive-terminal** (invariant): A failed, released or completed stream
MUST yield no subsequent archive bytes, with release before completion
distinct from a successful end.

**REQ-archive-live** (behavior): Archive MUST complete successfully when
inputs are valid and finite, selected paths and metadata are admitted,
dependencies and the destination succeed and cancellation stays down.

**REQ-archive-finite** (behavior): Each archive request MUST finish when
its finite input demands and supplied functions finish or cancellation
stops them.

> Oracles: compare uncompressed tar output byte for byte with the pinned Git
> oracle's tar archives; compare zip entries, CRC, times, modes, comments and
> header metadata with the pinned Git oracle's zip archives, qualifying
> compression-dependent fields. Exercise prefix, mtime, export-ignore,
> export-subst, paths over 100 bytes, executable, symlink, gitlink and
> added entries.
> Deliberate differences: only supplied reference names are expanded;
> a path given twice, or beneath a path given as a file, is refused
> where git emits both;
> default export safety is unconditional and configured command filters need
> the explicit native profile; default outbound conversions apply even above core.bigFileThreshold,
> where native archive's unconverted streaming shortcut skips them
> unless export-subst forces buffering. Source failures and optional
> filter failures retain their governing contracts' stricter policies.
