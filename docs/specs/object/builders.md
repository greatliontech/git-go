# Building and validating objects

Canonical domain constructors (for blobs, trees, commits, tags, tree entries, and gitlinks) and copy-on-write modifiers (for modifying trees, putting or deleting paths, extracting commit or tag specifications, and rebuilding modified commits or tags) build immutable domain objects from structured fields (commit specs, tag specs, tree entries, header values, and person identities). Constructors validate framing and object-model invariants upfront and compute the object id synchronously in memory without storage I/O. [Views](views.md) inspect arbitrary stored bytes; [object stores](store.md) persist objects. This specification also defines path-security admission, the native Git `hash-object` / `fsck` local check list, and raw object checking.

## Terminology

**invalid object** (term): the error kind caused by input violating a refusing construction, path-building or signing check.

**admitted tree path** (term): a nonempty `/`-separated relative path whose components satisfy every per-entry name check below and, when the mode is symbolic link, do not match a protected `.gitmodules` spelling.

**path tree building** (term): building or modifying a root tree and subtrees from slash-separated path mutations targeting a blob object (with executable flag), gitlink, non-empty subtree splice, or deletion.

**object check** (term): a named condition on fields or encoded object bytes, identified by its git `fsck` message id and default severity.

**raw object check** (term): a read-only examination of declared type bytes and object content under a hash format yielding local object-check findings without building or persisting an object.

**invalid object check options** (term): the error kind caused by an unknown check id or severity, an attempted fatal-check demotion, or a negative `largePathname` limit in a check severity policy.

**check severity policy** (term): explicit strictness and per-id severity overrides (`error`, `warning`, `ignore`, with fatal checks non-demotable) plus an optional nonnegative `largePathname` byte limit (default 4096).

**contextual metadata check** (term): a read-only examination of `.gitmodules` and `.gitattributes` entries in supplied trees using an object source to check target type, availability and content.

## Successful building

**REQ-object-builder-result** (behavior): Every successful canonical constructor (for blobs, trees, commits, and tags), copy-on-write transformation (for tree edits, path additions/deletions, and commit/tag updates) or policy-checked builder MUST yield a domain object exposing synchronous hash format, object kind, and object id, canonical content streaming and byte size, and bound in-memory domain relationships.

**REQ-object-builder-id** (wire, refines REQ-hash-object-id): Each built object's id MUST be computed from its kind, exact content length and canonical content under the identity specification.

**REQ-object-builder-no-io** (invariant): Canonical constructors, copy-on-write transformations and local validation MUST perform no storage publication, unheld target lookup, ambient identity lookup or clock reading; supplied domain objects retain their bound capabilities in memory, directory entry construction requires a tree target, and tag construction derives target kind from the target object (failing on format mismatch first).

**REQ-object-builder-transform-commit** (behavior): Copy-on-write commit and tag transformations MUST extract a mutable commit or tag specification preserving all headers and bound tree, parent, and target capabilities for canonical commit or tag rebuilding.

**REQ-object-builder-exact-path** (structural): Arbitrary supplied raw object bytes and constructed domain objects MUST enter a store through [object stores](store.md), independently of strict `fsck` policy.

**REQ-object-builder-raw-readability** (invariant): Object persistence MUST respect the selected admission policy (validated persistence decorator versus raw persistence), refusing malformed links or policy violations under policy-checked persistence while allowing raw persistence unchanged.

**REQ-object-builder-syntax-path** (structural): Copy-on-write transformations for commits, tags, and trees MUST operate on commit, tag, and tree domain objects without requiring callers to hand-assemble Git wire bytes.

**REQ-object-builder-rebuild** (invariant): Constructing or transforming an object MUST identify the result by the newly produced bytes and their computed object id, never presenting modified bytes under the original id.

## Trees: order, modes, paths, and protected metadata

**REQ-object-builder-tree-order** (wire): A tree builder MUST order entries by unsigned-byte name comparison, treating directory names as followed by `/` and non-directory names as followed by NUL.

**REQ-object-builder-tree-duplicates** (behavior): Repeated entry names (including a file and directory sharing a name across intervening entries in tree order) MUST fail building with `duplicateEntries`.

**REQ-object-builder-tree-modes** (behavior): A tree builder MUST accept only modes `100644`, `100755`, `120000`, `040000` and `160000`, refusing any other mode as `badFilemode`.

**REQ-object-builder-tree-wire** (wire, refines REQ-object-view-tree-stream): Each built tree entry MUST be encoded as its octal mode without leading zeros, one space, its name, NUL and its binary digest.

**REQ-object-builder-tree-empty-name** (behavior): An empty entry name MUST fail building with `emptyName`.

**REQ-object-builder-tree-nul-name** (behavior): NUL in an entry name MUST fail building with `unencodableName`.

**REQ-object-builder-tree-full-path** (behavior): `/` in an entry name MUST fail building with `fullPathname`.

**REQ-object-builder-tree-dot** (behavior): An entry name `.` MUST fail tree construction and checking with `hasDot`.

**REQ-object-builder-tree-dotdot** (behavior): An entry name `..` MUST fail tree construction and checking with `hasDotdot`.

**REQ-object-builder-tree-dotgit** (behavior): Under path-tree building and `fsck` tree checking, an entry name matching a protected `.git` spelling (NTFS case-insensitive `.git` or `git~1` with trailing dots/spaces before end/`:`/`/`/`\` at start or after `\`; HFS UTF-8 case-insensitive `.git` ignoring U+200C..U+200F, U+202A..U+202E, U+206A..U+206F and U+FEFF before end/`/`) MUST fail with `hasDotgit`.

**REQ-object-builder-tree-long-name** (behavior): Under path-tree building and `fsck` tree checking, a name exceeding the policy byte limit (4096 default) MUST fail with `largePathname`.

**REQ-object-builder-tree-null** (behavior): An entry with the unset or null id MUST fail tree entry construction, path-tree building and `fsck` tree checking (`nullSha1`).

**REQ-object-builder-tree-name-bytes** (invariant): A name passing the entry name checks MUST NOT be refused for non-UTF-8 or arbitrary non-NUL bytes.

Protected metadata spellings for `.gitmodules`, `.gitattributes`, `.gitignore` and `.mailmap` use the HFS ignored-codepoint rule above and NTFS case-insensitive matching for the full dot-name, the first six letters plus `~1`..`~4`, or an 8-byte short name formed from fallback stems `gi7eba`, `gi7d29`, `gi250a`, `maba30` plus `~` and digits (with trailing dots/spaces before end or `:`, and after `\` for `.gitmodules`).

**REQ-object-builder-gitmodules-link** (behavior): A symbolic link under any protected `.gitmodules` spelling MUST fail with `gitmodulesSymlink`.

**REQ-object-builder-gitattributes-link** (behavior): A symbolic link under any protected `.gitattributes` spelling MUST report `gitattributesSymlink` without builder refusal.

**REQ-object-builder-gitignore-link** (behavior): A symbolic link under any protected `.gitignore` spelling MUST report `gitignoreSymlink` without builder refusal.

**REQ-object-builder-mailmap-link** (behavior): A symbolic link under any protected `.mailmap` spelling MUST report `mailmapSymlink` without builder refusal.

## Building trees from paths

**REQ-object-builder-path-admission** (behavior): Path tree building MUST enforce component framing (`emptyName`, `unencodableName`, `hasDot`, `hasDotdot`), while opt-in path-security admission additionally enforces `hasDotgit`, `gitmodulesSymlink` and `largePathname`.

**REQ-object-builder-path-modes** (behavior): Path tree building MUST reject any leaf path mode other than `100644`, `100755`, `120000` or `160000` (and any tree-edit mode other than `100644`, `100755`, `120000`, `160000` or a non-empty `040000` subtree) as invalid object with `badFilemode` (or `badTree` for an empty `040000` subtree edit).

**REQ-object-builder-path-conflicts** (behavior): Duplicate paths or a path that is a strict `/`-delimited prefix of another MUST fail path tree building as invalid object with `duplicateEntries`.

**REQ-object-builder-path-result** (behavior): Successful path tree building MUST yield the root tree and every modified/created subtree as canonical tree objects linked in memory.

**REQ-object-builder-path-leaves** (invariant): Non-directory entries across the resulting trees MUST correspond one-for-one with the surviving leaf paths (including entries inside any spliced non-empty `040000` subtree), modes and target ids.

**REQ-object-builder-path-directories** (invariant): A subdirectory below the root MUST exist in the result if and only if at least one surviving leaf path lies beneath it.

**REQ-object-builder-path-subtree-entry** (wire): Each directory entry in a built tree MUST have mode `040000` and the id of the built subtree at that path.

## Commit, tag, and blob fields

**REQ-object-builder-commit-order** (wire): A commit builder MUST write `tree`, `parent` lines in supplied order, `author`, `committer`, optional `encoding`, extra headers in supplied order, an empty line and the message bytes.

**REQ-object-builder-parent-repeat** (behavior): A repeated parent id MUST fail commit building with `duplicateParent`.

**REQ-object-builder-required-people** (behavior): Missing author or committer fields MUST fail commit building with `missingAuthor` or `missingCommitter`.

**REQ-object-builder-required-tree** (behavior): A missing tree field MUST fail commit building with `missingTree`.

**REQ-object-builder-ident-wire** (wire): An encoded identity MUST be `<name> <<email>> <decimal-seconds> <+|-><HHMM>\n` without leading zeros on seconds except `0`.

**REQ-object-builder-ident-name** (behavior): A name containing `<`, `>`, NUL, LF or trailing space/tab MUST fail identity building with `unencodableIdentity`.

**REQ-object-builder-ident-email** (behavior): An email containing `<`, `>`, NUL or LF MUST fail identity building with `unencodableIdentity`.

**REQ-object-builder-ident-email-missing** (behavior): An identity line without email delimiters in raw or `fsck` validation MUST fail with `missingEmail`.

**REQ-object-builder-ident-date** (behavior): Under `fsck` validation (unless `badDate` is demoted by policy), missing, negative or nondecimal seconds MUST fail with `badDate`, whereas programmatic commit/tag construction admits signed 64-bit Unix seconds.

**REQ-object-builder-ident-overflow** (behavior): Seconds outside signed 64-bit range MUST fail with `badDateOverflow`.

**REQ-object-builder-ident-zone** (behavior): A timezone other than `+`/`-` and four decimal digits (or offset minutes outside `[-5999, +5999]`) MUST fail with `badTimezone`.

**REQ-object-builder-ident-empty** (behavior): Empty name or email bytes MUST be accepted by programmatic identity construction (encoding zero identity as `" <> 0 +0000\n"`), while `fsck` reports `missingNameBeforeEmail` when a line begins with `<`.

**REQ-object-builder-ident-zone-kept** (wire): Programmatic identity encoding MUST preserve offset minutes within `[-5999, +5999]`, while raw objects preserve arbitrary zone tokens.

**REQ-object-builder-commit-nul** (behavior): NUL in any commit header MUST fail building with `nulInHeader`, while NUL in a commit message reports `nulInCommit` under `fsck` validation.

**REQ-object-builder-message-bytes** (wire): Builders MUST copy supplied message bytes without transcoding or appending a trailing newline.

**REQ-object-builder-header-name** (behavior): An extra header name that is empty or contains space, NUL or LF MUST fail with `unencodableHeader`.

**REQ-object-builder-header-reserved** (behavior): An extra header matching a reserved structural header name (`tree`, `parent`, `author`, `committer`, `encoding` on commits; `object`, `type`, `tag`, `tagger` on tags) MUST fail with `reservedHeader`, whereas `gpgsig` and `gpgsig-*` headers are admitted under standard header framing rules.

**REQ-object-builder-header-value** (wire): Multiline header values MUST be encoded with one leading space before each continuation line and terminated by LF, with canonical constructors rejecting `\r\n` or a trailing `\n` inside a header value.

**REQ-object-builder-header-nul** (behavior): NUL in any header value MUST fail building with `nulInHeader`.

**REQ-object-builder-tag-order** (wire): A tag builder MUST write `object`, `type`, `tag`, optional `tagger`, extra headers in supplied order, an empty line and the message bytes.

**REQ-object-builder-tag-fields** (behavior): Missing target, declared type or tag name fields MUST fail tag building with `missingObject`, `missingTypeEntry` or `missingTagEntry`; an omitted tagger reports `missingTaggerEntry` under `fsck` while programmatic construction omits the `tagger` line.

**REQ-object-builder-tag-type** (behavior): A declared target type outside the four object kinds MUST fail tag building with `badType`.

**REQ-object-builder-tag-name** (behavior): Canonical tag construction MUST require a non-empty single-line tag name without NUL or LF, and `fsck` checking additionally reports `badTagName` when `refs/tags/<name>` fails native Git ref-name validation.

**REQ-object-builder-blob** (wire): A blob constructor MUST use all supplied bytes as content without conversion or content-validity checks.

## Raw validation and error precedence

**REQ-object-builder-raw-check** (behavior): Raw object checking MUST evaluate the native local conditions in the table below directly on the supplied type and content bytes without canonicalizing or persisting, returning findings in a validation report.

**REQ-object-builder-raw-policy** (behavior): Raw checking MUST apply the supplied check severity policy to its findings, failing with invalid object check options on unknown ids/severities, fatal demotions or negative `largePathname` limits before content examination.

**REQ-object-builder-check-data** (behavior): Every validation finding MUST carry its check id, default and effective severity, and affected field/entry and byte offset as structured data.

**REQ-object-builder-tag-extra-check** (behavior): Tag builders MUST accept extra non-reserved tag headers without refusal, while raw checking reports `extraHeaderEntry` (default `ignore`) only when elevated by policy.

| Check id | Condition | Severity |
|---|---|---|
| `unknownType` | Stored declared type outside the four | error |
| `extraHeaderEntry` | Extra tag header after known headers | ignore |
| `badTree` | Tree entry syntax cannot be read | error |
| `emptyName` / `fullPathname` / `hasDot` / `hasDotdot` / `hasDotgit` | Invalid or protected tree entry name | warning |
| `largePathname` | Entry name over policy limit (4096 default) | warning |
| `nullSha1` / `zeroPaddedFilemode` | Null tree-entry id or leading `0` mode byte | warning |
| `badFilemode` | 16-bit mode is not a canonical value | info |
| `duplicateEntries` / `treeNotSorted` | Repeated name or unsorted tree entries | error |
| `gitmodulesSymlink` | Protected `.gitmodules` name is a symlink | error |
| `gitattributesSymlink` / `gitignoreSymlink` / `mailmapSymlink` | Protected metadata symlink | info; report |
| `nulInHeader` / `unterminatedHeader` | NUL before header end or missing separator/LF | fatal |
| `missingTree` / `badTreeSha1` / `badParentSha1` | Missing or malformed commit tree/parent id | error |
| `missingAuthor` / `multipleAuthors` / `missingCommitter` | Missing or repeated commit author/committer | error |
| `missingNameBeforeEmail` / `missingSpaceBeforeEmail` / `badName` / `missingEmail` / `badEmail` | Malformed identity name/email framing | error |
| `missingSpaceBeforeDate` / `badDate` / `zeroPaddedDate` / `badDateOverflow` / `badTimezone` | Malformed identity timestamp/timezone | error |
| `nulInCommit` | NUL in commit message body | warning |
| `missingObject` / `badObjectSha1` / `missingTypeEntry` / `missingType` / `badType` / `missingTagEntry` / `missingTag` | Missing or malformed tag target, type or tag line | error |
| `badTagName` / `missingTaggerEntry` | Invalid tag ref name or omitted tagger line | info |
| `badGpgsig` / `badHeaderContinuation` | Unterminated tag signature or continuation line | error |

**REQ-object-builder-invalid-data** (behavior): An invalid object error MUST carry at least one failed check's id and affected field or entry.

**REQ-object-builder-invalid-distinct** (behavior): Invalid object MUST be distinguishable from malformed and every object-identity error kind.

**REQ-object-builder-format-first** (behavior): A supplied non-absent id of another hash format MUST fail building with format mismatch before field checks or hashing.

**REQ-object-builder-check-first** (behavior): With no format mismatch, a failed refusing field check MUST fail building as invalid object before hashing.
