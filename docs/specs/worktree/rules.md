# Ignore and attribute rules

Rules classify a tree path independently of tracking it. Their sources
are explicit values: content inside a tree, repository-local rules,
and external rules supplied by
[host environment snapshots](../repository/host.md) and
[configuration](../repository/configuration.md).
The native baseline is the pinned Git oracle. Pattern evaluation
uses the [byte matcher](../trees/pathspec.md#byte-matcher), not the
pathspec parser or pathspec's literal-first matching.

## Terminology

**rule set** (term): ordered ignore or attribute sources, their
directory bases, an explicit choice of in-tree content source, and
matching options, assembled into a value answering path questions.

**rule origin** (term): a source's kind and identity, its rule file
path and one-based physical line when file-backed, otherwise its
caller-supplied entry position, together with the deciding pattern.

**attribute state** (term): one of set, unset, unspecified, or a byte
string value, including an empty string; unspecified is distinct from
unset and from an empty value.

**invalid attribute name** (term): the error kind caused by a requested
attribute name that is empty, starts with `-`, or contains a byte other
than ASCII letters, digits, `-`, `_` or `.`.

**rule limit exceeded** (term): the error kind caused by an oversized
repository-local, user or explicitly requested ignore file, whose
native reader treats failure to admit that source as fatal.

## Sources and assembly

**REQ-worktree-rules-explicit** (structural, refines REQ-host-core-resolved): A
rule set MUST receive its sources and options as resolved inputs,
without consulting configuration or host environment during evaluation.

**REQ-worktree-rules-sources** (structural): A rule set MUST admit in-tree files,
repository-local rules and external user or system rules as independent
sources, including supplied bytes without any directory repository.

**REQ-worktree-rules-tree-source** (behavior): In-tree rule reading MUST use the
caller-selected file tree, index snapshot or tree object, or explicitly
ordered fallback among them, rather than infer a source from the tree
being compared.

**REQ-worktree-rules-tree-files** (wire): In-tree rules MUST be read from
`.gitignore` or `.gitattributes` in the root and each directory leading
to the subject's containing directory, with that directory as the
source's pattern base.

**REQ-worktree-rules-local-files** (wire): Directory repository rules MUST come
from `info/exclude` and `info/attributes` in the common directory,
with the tree root as their pattern base.

**REQ-worktree-rules-external-base** (behavior): Caller-supplied and external
rule sources MUST use the tree root as their pattern base.

**REQ-worktree-rules-user-files** (behavior, refines REQ-config-core): Core rule sets
accept pure typed options with zero `git config` key parsing or
environment reads; when compatibility translation maps `core.excludesFile` and
`core.attributesFile`, it MUST apply configuration pathname conversion,
defaulting respectively to `$XDG_CONFIG_HOME/git/ignore` and
`$XDG_CONFIG_HOME/git/attributes`, with unset or empty `XDG_CONFIG_HOME`
using `$HOME/.config` from the supplied host environment snapshot.

**REQ-worktree-rules-user-default-absent** (behavior): With no configured user
file and no nonempty `XDG_CONFIG_HOME` or supplied `HOME`, compatibility
MUST supply no default user rule file.

**REQ-worktree-rules-system-file** (behavior, refines
REQ-host-like-git-variables): When compatibility translation assembles Git-profile rule
sources, it MUST supply the Git installation's `etc/gitattributes` unless
the supplied `GIT_ATTR_NOSYSTEM` boolean is true, with no system ignore
source.

**REQ-worktree-rules-isolated** (behavior, refines REQ-config-isolated-profile): Isolated
assembly MUST add no ambient user or system rule source, including a
`core.excludesFile` or `core.attributesFile` named by repository
configuration.

**REQ-worktree-rules-native-selection** (behavior): Like-git attribute assembly
MUST select index alone for cached requests; otherwise the default
attribute tree when selected; otherwise file-tree then index fallback
for ordinary checking and inbound conversion, or index then file-tree
fallback for checkout, retaining local and external sources throughout.

**REQ-worktree-rules-default-tree** (behavior): When compatibility translation resolves the
default attribute tree, it MUST choose from an explicit attribute-source tree
option, then `GIT_ATTR_SOURCE`, then `attr.tree`, in that precedence, for every
attribute lookup, including conversion.

**REQ-worktree-rules-default-tree-invalid** (behavior): A default attribute tree
that cannot be resolved MUST be ignored when chosen from `attr.tree`,
and otherwise fail with attribute rules unavailable carrying the
requested tree and resolution cause.

**REQ-worktree-rules-ignore-fallback** (behavior): Like-git ignore assembly MUST
use the file-tree rule file first and an index fallback only for a
missing file whose index entry has the skip flag.

**REQ-worktree-rules-link** (invariant, refines REQ-filesystem-final-link): Reading an
in-tree rule file MUST NOT dereference its final component when that
component is a symbolic link to obtain rules.

**REQ-worktree-rules-file-kind** (behavior): A file-tree rule source with a
final symbolic link or absent entry MUST contribute no file at that
location, permitting an explicitly selected fallback.

**REQ-worktree-rules-file-directory** (behavior): A directory at a file-tree
rule-file path MUST contribute an available empty source, ending
fallback at that path.

**REQ-worktree-rules-attr-leading-link** (behavior): File-tree attribute reading
MUST follow symbolic links in leading components within the root,
failing with outside root if their resolution leaves it.

**REQ-worktree-rules-ignore-leading-link** (behavior): Ignore evaluation using a
file tree MUST refuse a subject beyond a symbolic link with outside
root when resolution leaves the root, otherwise no entry carrying the
component where a directory was needed, without reading rules through
that link.

**REQ-worktree-rules-fallback** (behavior): Explicit fallback selection MUST use
the first available source at a rule path, including an empty readable
file or a directory, proceeding past absent, final-link or size-skipped
sources but not past a source read failure.

**REQ-worktree-rules-blob-source** (behavior): An index or tree rule source MUST
read the named blob's bytes, including link-target bytes when the entry
is a symbolic link, without resolving those bytes as another path.

**REQ-worktree-rules-index-attributes** (behavior): An index attribute source
MUST select stage 0, or stage 2 for a conflicted rule path, with no
selected entry contributing no file at that location.

**REQ-worktree-rules-nonblob** (behavior): A selected rule entry whose object is
not a blob MUST contribute no rule file rather than parse its bytes as
patterns.

> Git's blob attribute reader accepts a symbolic link's stored text as
> rules; it does not follow the link. A file-tree link is not read as
> a regular rule file. Explicit index or tree-source selection can
> therefore supply such text. Attribute source selection does not remove
> `info/attributes`.

**REQ-worktree-rules-optional** (behavior): An absent optional rule file MUST
contribute no rules without creating it.

**REQ-worktree-rules-lazy** (invariant): Lazy reading and caching MUST preserve
the answer, deciding origins and diagnostics of uncached evaluation
over the same selected source contents.

**REQ-worktree-rules-read-instance** (invariant): Each rule file read MUST use
one file instance, without mixing bytes from concurrent replacements.

**REQ-worktree-rules-fresh-files** (invariant): A query using file-tree sources
MUST use rule-file contents current during that query, including after
a file was replaced since an earlier query.

**REQ-worktree-rules-value-stable** (invariant): A rule set's source selection,
order, options and supplied rule bytes MUST remain unchanged by later
changes to the caller's input buffers.

**REQ-worktree-rules-no-write** (invariant): Rule assembly and evaluation MUST
write nothing and run no program.

## Ignore file syntax and matching

**REQ-worktree-rules-ignore-lines** (wire): Ignore parsing MUST accept LF and
CRLF physical lines, a final line without LF, and an initial UTF-8
BOM, discarding that BOM and the physical line endings.

**REQ-worktree-rules-ignore-comments** (wire): An empty ignore pattern or a line
whose first byte is `#` MUST contribute no rule, with leading spaces
otherwise remaining part of the pattern.

**REQ-worktree-rules-ignore-spaces** (wire): Ignore parsing MUST discard trailing
unescaped ASCII spaces, retaining tabs and backslash-escaped spaces,
and retaining spaces when the line ends in an unmatched backslash.

**REQ-worktree-rules-negation** (wire): A leading unescaped `!` in an ignore
pattern MUST make it an inclusion rule rather than an exclusion rule.

**REQ-worktree-rules-escapes** (wire): Leading `\#` and `\!` MUST denote literal
initial hash and exclamation bytes, with escapes elsewhere interpreted
by the byte matcher.

**REQ-worktree-rules-directory-pattern** (behavior): A final `/` in either rule
syntax MUST restrict the pattern to directory subjects and be removed
before matching, with a symbolic link not a directory subject.

**REQ-worktree-rules-basename** (behavior): A pattern containing no `/` after
removal of its directory-only suffix MUST match the subject's basename
at any depth below the source base, using the byte matcher without
the pathname flag.

**REQ-worktree-rules-anchored** (behavior): A pattern with a leading or interior
`/` MUST match the entire path relative to its source base with the
pathname flag, removing one leading slash from the pattern.

**REQ-worktree-rules-prefix-match** (behavior): Rule matching MUST evaluate
basename and anchored/pathname patterns consistently with byte-matcher
semantics and literal-prefix fast paths:

- For a basename pattern (no `/` after stripping any directory-only
  trailing `/`): match the subject's basename with the pathname flag disabled
  and the active case-folding rule applied (evaluating plain literal and
  leading-`*` literal-suffix patterns directly or via the byte matcher with
  identical outcomes).
- For an anchored/pathname pattern (leading or interior `/` before
  stripping any directory-only trailing `/`): strip one leading `/` if
  present, require the subject path to lie strictly beneath the source base
  directory (`base` empty, or subject beginning with `base` followed by `/`
  under the active case-folding rule) with `name` the relative remainder
  after `base/`, and match `name` against the full stripped pattern under
  the pathname flag and active case-folding rule so component-boundary `**`
  rules observe any preceding non-slash bytes (for example, `di**/b` does
  not treat `**` as component-bounded, whereas `**/b` and `a/**/b` do).

**REQ-worktree-rules-case** (behavior): Matching MUST apply the rule set's
casefold option to literal comparisons and to the byte matcher's
casefold flag, with compatibility translation obtaining it from `core.ignoreCase` and
the core defaulting to case-sensitive matching.

**REQ-worktree-rules-malformed-glob** (behavior): A malformed wildcard expression
MUST fail to match without failing rule-file parsing.

> Stars, question marks, bracket expressions and component-boundary
> double stars have the byte matcher's definitions. Preceding literal bytes
> remain part of the component when evaluating component-bounded double stars:
> both ignore rule `di**/b` and pathspec `:(glob)di**/b` treat `**` as
> ordinary non-slash stars.
> Neither rule syntax performs shell expansion or Unicode folding.

**REQ-worktree-rules-ignore-order** (behavior): Ignore evaluation MUST choose the
last matching pattern in the first matching level of this descending
precedence: caller-supplied inline patterns, nearest `.gitignore` then
each ancestor's, then external ignore sources, with later supplied
sources within a level outranking earlier ones.

**REQ-worktree-rules-ignore-file-order** (behavior): Compatibility ignore assembly
MUST accept an ordered list of typed external ignore-source entries —
explicit ignore-file paths and standard-exclude markers — preserving
their supplied order and expanding each standard-exclude marker in place
into the user ignore file followed by repository `info/exclude`.

**REQ-worktree-rules-ignore-answer** (behavior): Ignore evaluation with no
excluded ancestor MUST answer ignored for a winning exclusion and not
ignored for a winning inclusion or no matching pattern.

**REQ-worktree-rules-parent-exclusion** (behavior): A subject below an excluded
directory MUST remain ignored regardless of descendant inclusion
patterns, with the excluded ancestor's deciding rule as its origin.

**REQ-worktree-rules-parent-walk** (behavior): Ancestor exclusion MUST be decided
from the root downward, stopping at the first excluded directory
without consulting rule files inside it.

**REQ-worktree-rules-ignore-origin** (behavior): An ignore answer MUST carry the
deciding rule origin, including for a winning inclusion, or explicit
absence of an origin when nothing matched.

**REQ-worktree-rules-tracked** (invariant): Direct ignore evaluation MUST be
independent of whether the subject is tracked; consumers deciding
whether to add or list untracked files apply their tracking policy.

## Attributes

**REQ-worktree-rules-attr-lines** (wire): Attribute parsing MUST interpret a line
as a pattern followed by zero or more whitespace-separated attribute
assignments, ignoring leading and trailing space, tab, CR and LF and
lines empty or beginning with `#` after that leading whitespace.

**REQ-worktree-rules-attr-quote** (wire): Attribute pattern parsing MUST accept
git C-style double-quoted patterns, including escaped whitespace and
octal bytes, falling back to the first whitespace-delimited token when
C-style unquoting fails, as git's parser does.

**REQ-worktree-rules-attr-file-bytes** (behavior): File-tree, repository-local
and external attribute file parsing MUST remove an initial UTF-8 BOM on line 1,
strip an optional CR preceding LF, accept a final line without LF and treat a
zero byte as ending that physical line's interpreted text while continuing at
the next line.

**REQ-worktree-rules-attr-blob-bytes** (behavior): Index and tree attribute
blob parsing MUST apply the same initial UTF-8 BOM removal, CRLF stripping,
final-line acceptance and per-line zero-byte truncation as attribute file
parsing.

**REQ-worktree-rules-value-bytes** (behavior): Supplied byte sources MUST
apply unified byte framing and raw-byte size admission directly for both
attribute and ignore sources.

**REQ-worktree-rules-attr-assignment** (wire): Attribute assignments MUST decode
`name` as set, `-name` as unset, `!name` as unspecified and
`name=value` as a byte-string value, with no quote or escape decoding
in the value and a prefix `-` or `!` taking precedence over `=value`.

**REQ-worktree-rules-attr-names** (wire): Attribute names MUST use nonempty ASCII
letters, digits, `-`, `_` and `.`, without an initial `-`, comparing
names and values case-sensitively regardless of pattern casefold.

**REQ-worktree-rules-attr-reserved** (behavior): A rule assignment or macro name
beginning `builtin_` MUST invalidate its whole line.

**REQ-worktree-rules-attr-invalid** (behavior): An attribute line with an invalid
assignment name, prohibited macro definition or negative pattern MUST
be skipped in its entirety with a diagnostic naming source, physical
line and cause, leaving other lines effective.

**REQ-worktree-rules-attr-order** (behavior): Attribute evaluation MUST decide
each name independently by the last assignment on the last matching
line in the first level supplying that name: `info/attributes`, nearest
`.gitattributes` then ancestors, user attributes, system attributes.

**REQ-worktree-rules-attr-unspecified** (behavior): A winning `!name` assignment
MUST answer unspecified and prevent lower-precedence assignments from
supplying that name.

**REQ-worktree-rules-attr-no-inheritance** (invariant): An attribute pattern
matching a directory MUST NOT assign its attributes to descendants
merely because they are below that directory.

**REQ-worktree-rules-attr-default** (behavior): An attribute with no deciding
assignment MUST answer unspecified, with no rule origin.

**REQ-worktree-rules-attr-origin** (behavior): Each requested attribute answer
MUST carry its deciding rule origin, with a macro-derived answer also
identifying the expansion's definition and invocation chain.

**REQ-worktree-rules-attr-all** (behavior): An all-attributes query MUST yield
each non-unspecified ordinary attribute exactly once with its state
and origin, including macro names that are set.

**REQ-worktree-rules-subject-kind** (behavior): Rule queries MUST use the
explicitly supplied file or directory subject kind, without requiring
the subject to exist, with directory queries corresponding to native
attribute queries ending in `/`, except for `builtin_objectmode`'s
operation-specific mode lookup.

**REQ-worktree-rules-pathspec** (behavior, refines REQ-pathspec-attribute-source): A
rule set supplying pathspec attributes MUST expose its four states
unchanged, including unspecified from an available empty rule set.

**REQ-worktree-rules-objectmode** (behavior): A request for `builtin_objectmode`
MUST return the mode as six-digit octal text from the file tree's
non-dereferencing metadata for check-in and ordinary checking, or from
the index's stage-0 entry for checkout and cached requests, regardless
of any selected attribute tree; an absent index entry is unspecified,
while a failed file-tree lookup, including absence, fails with
attribute rules unavailable carrying its cause, except for inherited
outside root or cancellation errors.

**REQ-worktree-rules-objectmode-directory** (behavior): A check-in mode lookup
for a directory MUST report submodule mode when its index entry is a
submodule or, with no index entry, its repository HEAD resolves,
otherwise directory mode.

> Ordinary names include `text`, `eol`, `working-tree-encoding`,
> `ident`, `filter`, `diff`, `merge`, `whitespace`, `export-ignore`,
> `export-subst`, `delta`, `encoding` and `conflict-marker-size`.
> They are not a whitelist: custom names and legacy `crlf` are accepted.
> The `builtin_` namespace is reserved;
> `builtin_objectmode` is computed, not a rule assignment, and is not
> included in an all-attributes query. Conversion effects are in
> [content conversions](filters.md); diff classification uses the same
> states through [tree comparison](../trees/compare.md).

## Attribute macros

**REQ-worktree-rules-macro-definition** (wire): `[attr]name` followed by attribute
assignments MUST define that name's expansion without matching paths.

**REQ-worktree-rules-macro-scope** (behavior): Macro definitions MUST be accepted
only in root `.gitattributes`, repository `info/attributes`, user and
system attribute sources, never in a subdirectory's `.gitattributes`.

**REQ-worktree-rules-macro-precedence** (behavior): The highest-precedence, last
definition of a macro MUST supply its expansion for the entire query,
regardless of whether its definition precedes its invocation line.

**REQ-worktree-rules-binary** (behavior): The built-in lowest-precedence macro
`binary` MUST expand to `-diff -merge -text` when set.

**REQ-worktree-rules-macro-expansion** (behavior): Attribute resolution MUST
visit assignments in descending precedence and right-to-left within
a line, deciding an undecided name once and, only when that decision
sets a macro, immediately visiting its expansion right-to-left before
continuing the invoking line.

> Unset, unspecified and string-valued macro assignments do not expand.
> An explicit unspecified decision is already decided. Recursive macro
> cycles terminate because a name is decided once; a later explicit
> assignment on the same line can outrank a macro's expansion.

## Limits and diagnostics

**REQ-worktree-rules-attr-size** (behavior): An attribute source of at least
104857600 bytes MUST contribute no rules and report a size diagnostic.

**REQ-worktree-rules-attr-line-size** (behavior): An otherwise nonblank,
noncomment attribute line whose interpreted length is at least 2048
bytes MUST be skipped with a line-length diagnostic, using unified
attribute line framing before measuring.

**REQ-worktree-rules-ignore-size** (behavior): Ignore source size admission MUST
enforce the 104857600-byte limit against raw source byte length, rejecting a
source whose raw byte count is strictly greater than the limit.

**REQ-worktree-rules-ignore-size-result** (behavior): An oversized ignore source
MUST contribute no patterns with a size diagnostic when in-tree, and
otherwise fail with rule limit exceeded carrying source, size and
limit when repository-local, user or explicitly requested external.

**REQ-worktree-rules-ignore-zero** (wire): An ignore line containing a zero byte
MUST use only the bytes preceding that zero as its pattern, continuing
parsing at the next physical newline.

**REQ-worktree-rules-diagnostics** (behavior): A query MUST return diagnostics
from the sources needed for its answer as structured data, independent
of whether those sources were already cached.

> Both limits are 100 MiB (104857600 bytes), not 100 decimal MB. Attribute
> readers reject equality (`>= 104857600`); ignore readers reject raw sizes
> strictly greater than 104857600 bytes uniformly across file, blob, and
> byte sources. Ignore lines have no separate 2048-byte limit. Native
> diagnostics go to stderr; returning them as data here does not change
> pattern answers. An available source containing only skipped lines is
> still available.

## How operations end

**REQ-worktree-rules-assembly-success** (behavior): Successful assembly MUST
yield a rule set preserving the supplied source selection and order.

**REQ-worktree-rules-assembly-outcomes** (behavior): Assembly MUST end in success,
invalid configuration for failed like-git option translation, rule
limit exceeded, attribute rules unavailable for a failed explicit tree
selection, a source read error if assembly reads a source, or cancelled,
each only with its defined cause.

**REQ-worktree-rules-ignore-outcomes** (behavior): Ignore evaluation MUST end in
its specified answer, outside root, capability missing, rule limit
exceeded, no entry for a leading symbolic link, a required source's
storage or object-read error, or cancelled, each only with its defined
cause.

**REQ-worktree-rules-attr-outcomes** (behavior): Attribute evaluation MUST end in
its specified answers, outside root, invalid attribute name,
attribute rules unavailable or cancelled, each only with its defined
cause.

**REQ-worktree-rules-attr-unavailable** (behavior, refines
REQ-pathspec-attribute-failure): A required attribute source or mode lookup
that fails for a cause other than cancellation or outside root MUST
fail the query with attribute rules unavailable, carrying subject path,
source identity and the underlying error.

**REQ-worktree-rules-ignore-read-failure** (behavior): A required ignore source
read that fails outside the specified absence and size-skip cases MUST
fail the query with that source error rather than treat it as empty.

**REQ-worktree-rules-name-kind** (behavior): Invalid attribute name and rule
limit exceeded MUST each be distinguishable from every other library
error kind.

**REQ-worktree-rules-name-data** (behavior): Invalid attribute name MUST carry
the offending requested name.

> Invalid names in a rule line skip that line; invalid names in a query
> reject the query. Optional absence, non-regular file-tree entries and
> explicit size skips are not source-read errors. A genuine read
> failure is not evidence that every attribute is unspecified or that a
> path is not ignored. Native git warns and skips unreadable in-tree
> ignore files, `info/exclude`, user ignore files, `info/attributes`,
> user attributes and system attributes. At check-in it falls back to
> the index after an unreadable file-tree attribute file. All such read
> failures fail here: a deliberate divergence following the pathspec
> contract for attributes, rather than silently omitting rules.

## When success is owed

**REQ-worktree-rules-live-assembly** (behavior): Assembly MUST succeed when its
selected options translate, its default attribute tree resolves or
qualifies to be ignored, any required reads succeed and cancellation
remains unraised.

**REQ-worktree-rules-live-query** (behavior): A query MUST succeed for a tree
path and valid requested names when required sources and mode facts
are available, no fatal source limit is exceeded, reads succeed and
cancellation remains unraised, with no prohibited leading link,
including no matching rule and files absent from the selected tree.

**REQ-worktree-rules-finite** (behavior): Assembly and evaluation over finite
sources MUST end after finitely many steps when their required source
demands end, including recursively defined macros.

## Errors owed ahead of others

**REQ-worktree-rules-query-precedence** (behavior): A query MUST reject a
non-tree path as outside root first, then an invalid requested
attribute name, then already-raised cancellation before source access.

**REQ-worktree-rules-assembly-cancel** (behavior): Assembly begun with
cancellation already raised MUST fail with cancelled before source
access or option translation.

## Interoperation

**REQ-worktree-rules-native-ignore** (behavior): With equivalent selected
sources and casefold, ignore answers and deciding rules MUST equal
the pinned Git oracle's non-indexed ignore evaluation and untracked-ignore source
ordering across standard-exclude markers, inline patterns and explicit
ignore files in the same order, except the specified failure on a
required unreadable source.

**REQ-worktree-rules-native-attributes** (behavior): With equivalent source
selection and subject kinds, ordinary attribute states MUST equal
the pinned Git oracle's named-attribute and all-attributes queries across live,
index-only and explicit attribute-source tree selections, except the
specified failure on a required unreadable source and the file tree's
outside-root refusal.
