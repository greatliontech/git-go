# Identity mapping

Mailmap assembles identity rules as
[attribute rules](../worktree/rules.md)
assemble sources. It consumes the parsed name and email of an
[object identity line](../object/views.md), leaving object reading and
writing unchanged. [Operations](../contracts/operations.md) and
[porcelain compositions](compositions.md) govern the calls. The native
baseline is the pinned Git oracle, with byte matching in the C locale.

## Values

**mailmap** (term): an immutable ordered rule set assembled from
explicit identity-mapping sources.

**mailmap source** (term): `.mailmap` in a selected file tree or tree
object, an explicitly selected blob, a supplied external file, or
supplied bytes.

**mailmap entry** (term): a parsed mapping with a required old email,
an optional old name and optional replacement name and email, with
rule origin, whose deciding pattern is the old name/email key.

**canonical identity** (term): the name and email after one mailmap
application, retaining each original field for which the chosen entry
provides no replacement.

**REQ-mailmap-inputs** (structural): Assembly MUST take ordered sources,
their content providers, resolved options and cancellation explicitly,
with evaluation taking a mailmap and name/email byte values.

**REQ-mailmap-stable** (invariant): An assembled mailmap MUST own an
unchanging interpretation of its source bytes, independent of later
changes to files, references or caller buffers.

**REQ-mailmap-no-write** (invariant): Assembly and identity resolution MUST
write nothing, run no program and refresh no timestamp.

**REQ-mailmap-original** (invariant): Mailmap resolution MUST leave stored
object content, ids, raw identity lines, dates and parsed object views
unchanged, returning mapped `(name, email)` fields as separate
structured values.

## Sources

**REQ-mailmap-order** (behavior): Compatibility assembly MUST read the worktree
root's `.mailmap`, then `mailmap.blob`, then `mailmap.file`, omitting
unselected sources and retaining this order rather than configuration
key order.

**REQ-mailmap-bare** (behavior): Bare assembly MUST omit the worktree file
and default an unset `mailmap.blob` to `HEAD:.mailmap`, without adding
that default beside an explicitly configured blob.

**REQ-mailmap-explicit-tree** (behavior): Explicit tree selection MUST read
that tree's root `.mailmap` blob through object path lookup, without
substituting the worktree or index for the requested tree.

**REQ-mailmap-config** (behavior): Compatibility assembly MUST translate
`mailmap.file` through configuration pathname conversion and
`mailmap.blob` through revision resolution, retaining source origins
and explicit host-path and revision inputs rather than reading ambient state.

**REQ-mailmap-absent** (behavior): An absent file or an unresolved native
blob expression MUST contribute no entries, including unborn bare HEAD
and a missing `.mailmap` at HEAD.

**REQ-mailmap-source-failure** (behavior): A required source read failure,
other than the stated optional absence, MUST retain its file-tree,
object-read or resolution error rather than yield a partial mailmap.

**REQ-mailmap-source-type** (behavior): A resolved object source that is not
a blob MUST fail with unexpected object type carrying its id and type.

**REQ-mailmap-links** (behavior): Worktree `.mailmap` reading MUST compose
REQ-worktree-rules-link and REQ-filesystem-final-link with file-tree confinement,
contributing no entries for a final symbolic link, while an external
file uses its supplied reader and a tree source reads blob bytes.

> Divergence: source failure fails assembly rather than returning a
> usable partial map. When `.mailmap` is a symbolic link, native mailmap
> loading attempts to open it, can emit an open error and continues with
> unmapped identities, whereas final-link exclusion here skips it without
> opening it. A configured file that is a directory can also be ignored by
> native callers; a reader's actual storage failure is retained here.
> No missing file is a failure.

## Byte grammar

**REQ-mailmap-file-lines** (behavior): File parsing MUST split lines at LF
without an arbitrary fixed chunk limit, accept a final line without LF, and
interpret each physical line only through its first NUL, without removing a
BOM or decoding quotes or escapes.

**REQ-mailmap-blob-lines** (behavior): Blob parsing MUST apply the same
unlimited LF line splitting, final-line acceptance, per-line NUL truncation,
and verbatim BOM/quote/escape handling as file parsing.

**REQ-mailmap-value-lines** (behavior): Supplied byte sources MUST use that
unified line-splitting, per-line NUL truncation, and raw-byte parsing rule
directly without requiring a separate file-vs-blob framing mode.

**REQ-mailmap-comment** (wire): A parsing unit whose first byte is `#`
MUST contribute no entry, with a later `#` an ordinary name byte or
ignored trailing material rather than an inline-comment delimiter.

**REQ-mailmap-pair** (wire): Pair parsing MUST take the first `<` and the
first following `>`, trim only space, tab, CR and LF from both
ends of the preceding name, retain email bytes untrimmed, and treat an
empty trimmed name as absent.

> Probe: `\vVT Name\f <new@x> <old@x>` maps `Old <old@x>` to
> `\vVT Name\f <new@x>`; VT and FF remain name bytes.

**REQ-mailmap-forms** (wire): A valid entry MUST interpret these four forms
as the following mapping fields, with N/E canonical and O/e original.

| Form | Match | Replace |
|---|---|---|
| `N <e>` | email e | name N |
| `<E> <e>` | email e | email E |
| `N <E> <e>` | email e | name N and email E |
| `N <E> O <e>` | name O and email e | name N and email E |

**REQ-mailmap-parse-fallback** (behavior): Parsing MUST skip a unit whose
first pair is absent or has empty email; otherwise parse at most one
second pair, allowing its email empty, and use the first pair's email
as the match email with no replacement email when the second pair
cannot be parsed, ignoring bytes following a valid second pair.

> `<e>` alone is a valid no-op entry. `<E> O <e>` changes only email
> for that name/email key. Whitespace before `#` does not make a
> comment: `  #NotComment <hash@x>` maps a name to `#NotComment`.
> `Valid <v@x> garbage` remains a name-only mapping; `Bad <>` is
> skipped. These are parser behavior, not a stricter mail grammar.

## Matching and resolution

**REQ-mailmap-match** (behavior): Matching MUST compare the complete email
and, when present, complete old name case-insensitively for ASCII
letters, with all other bytes significant and no Unicode folding.

**REQ-mailmap-simple-order** (behavior): For repeated email-only keys,
assembly MUST replace each supplied canonical field independently in
source and entry order, preserving an earlier field when the later
entry leaves that field absent.

**REQ-mailmap-specific-order** (behavior): For repeated name/email keys,
assembly MUST replace the entire mapping with the last entry for that
key, including absence of either canonical field.

**REQ-mailmap-specific** (behavior): Resolution MUST select a matching
name/email entry ahead of the email-only entry regardless of source
order, falling back to the email-only entry only when no name matches.

**REQ-mailmap-once** (behavior): Resolution MUST perform one lookup on the
original `(name, email)` fields, returning a structured canonical
identity that retains unmapped fields verbatim and never maps the
resulting canonical email or name again.

> Probe: an earlier `Specific <s@x> Old Name <old@x>` beats a later
> generic mapping even for `old name <OLD@X>`. A later
> `OnlyName <old@x>` preserves the canonical email from an earlier
> `File <file@x> <old@x>`. Precedence is not last whole-line wins.

## Endings

**REQ-mailmap-success** (behavior): Assembly and resolution MUST return a
complete immutable mailmap or a structured canonical `(name, email)`
identity respectively, with no-match inputs and skipped malformed units
being successful cases.

**REQ-mailmap-outcomes** (behavior): Assembly MUST end in a complete mailmap,
invalid porcelain options, invalid configuration, unexpected object
type, cancelled, or an error of a required configuration, revision,
object or file-tree operation; pure resolution against an assembled
mailmap ends in its canonical `(name, email)` identity.

**REQ-mailmap-precedence** (behavior): Assembly MUST reject initially invalid
source choices before already-raised cancellation and reads, then retain
each dependency's precedence.

**REQ-mailmap-live** (behavior): Assembly MUST succeed for valid finite
source selections when required translations and reads succeed or give
admitted absence and cancellation remains unraised, including a map with
no entries.

**REQ-mailmap-finite** (behavior): Every call MUST finish for finite input
when required providers finish, with pure resolution doing no I/O.

**REQ-mailmap-error-data** (behavior): Assembly failure MUST retain source
origin, underlying error kind and data, without returning a partial
mailmap as complete.
