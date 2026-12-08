# A repository in a directory

This is the `.git` directory realisation (`gitdir`) of
[a repository](assembly.md), assembled by wiring directory object,
reference, and index store openers with
[configuration](configuration.md) and [worktrees](../worktree/directory.md)
into an assembled repository (Design Law 3).
[Host environment, trust, and external program execution](host.md) and
[configuration](configuration.md) supply opt-in translated
environment/configuration options and discovery trust;
the native baseline is the pinned Git oracle. Layout resolution and
upward discovery report a resolved directory layout; opening
assembles its parts; initialization creates a new `.git` layout on disk.
Neither discovery nor opening is maintenance.

The `HEAD` signature, `<commondir>/config` `[core]`/`[extensions]` format
header, non-ref `.git` metadata file exclusion, and `<worktreeGitDir>` vs.
`<commonDir>` per-worktree reference routing below are always-on physical
layout rules of `.git` directories (`gitdir`), whereas
native-Git admission policies (`policy/*`), file rules (`rules/*`), `.gitconfig`
preference translation (`config/*`), and ambient OS inputs (`host`) remain
explicitly opt-in via `gitdir` typed options over core domain
interfaces and store option structures (with no bundled compatibility preset).

**REQ-repository-directory-initialization-adapter** (structural): Directory
creation (`gitdir`) MUST compose Git-style directory initialization (object and
reference store initialization) with explicit hash-format and reference backend
(`files` or `reftable`) options, initial `HEAD` selection, format
configuration, and optional main-worktree layout, using caller-supplied
translated options when honouring `init.*` configuration and `GIT_DEFAULT_*`
environment defaults.

**REQ-repository-directory-explicit-options** (structural, refines
REQ-architecture-no-implicit-bundle): `gitdir` opening and initialization
options MUST be defined in `gitdir` over core domain capability interfaces
(object validator, reference validator, worktree ignore matcher, worktree
filter, and configuration view) and store option structures, keeping
`policy/*`, `rules/*`, `syntax/*`, and `host` free of `gitdir` imports while
always enforcing physical `.git` layout invariants (`[core]`/`[extensions]`
format header, non-ref `.git` metadata exclusion, and per-worktree physical
reference routing).

## Terminology

**directory repository** (term): a repository whose parts are realised
by git's files, rooted at a repository directory and its common
directory, with a separate repository directory for each linked view.

**discovery report** (term): the repository directory, common directory,
optional worktree root and bare status found from a starting directory,
together with the path inputs and discovery provenance used to find it.

**reference storage root** (term): the directory beneath which a
directory repository keeps its shared references and its main view's
private references, selected by the reference layout's payload or,
without a payload, the common directory.

**unsupported format** (term): the error kind caused by an unsupported
repository version, an inadmissible known extension value or version
combination, or a compatibility hash declaration without the required
translation support, or a migration's proposed format containing
unknown or inadmissible extensions, or an unknown explicitly selected
or environment-default format.

**unknown extension** (term): the error kind caused by a version-1
repository declaring an extension the library does not implement.

**invalid repository input** (term): the error kind caused by creation
inputs whose settings contradict the selected formats or bare state,
or optional file paths that escape or collide with repository parts.

**location occupied** (term): the error kind caused by a creation
destination that exists, is nonempty and holds no repository.

**creation cleanup refused** (term): the error kind caused by cleanup
of creation residue finding an invalid staging-container identity or
attempting final-destination cleanup with an already recognisable
repository or unowned destination paths, carrying the location and
failed check.

> The existing no repository, untrusted, inconsistent parts, corrupt,
> storage failure, cancelled and outcome unknown kinds retain their
> meanings. Recognition is a signature check, not reference validation.

## Recognising and locating directories

**REQ-repository-directory-recognise** (behavior): Recognition MUST accept a candidate
exactly when its `HEAD` passes the signature below, its common `refs`
path is searchable and its selected object path is searchable, using
the real user's execute access, including git's acceptance of executable
non-directory paths at this signature stage.

**REQ-repository-directory-head-signature** (wire): The `HEAD` signature MUST accept a
symlink whose link text starts `refs/`, or a readable non-symlink whose
first 255 bytes begin with `ref:` followed by zero or more space, tab,
LF or CR bytes and `refs/`, or begin with at least 40 hexadecimal
characters in either letter case, accepting trailing bytes and
all-zero ids.

> Git checks either hash width before loading the repository format;
> every 64-digit id also has a 40-digit prefix. `ref:refs/` and
> `ref: refs/heads/.invalid` pass; `ref: HEAD` and 39 hex digits do not.
> Opening does not validate this reference value. A value the files
> layout judges broken remains a broken reference on reference reads
> and can be repaired through a batch; recognition does not make a null
> id a valid reference.

**REQ-repository-directory-common** (wire): Without a common-directory override, the
common directory MUST be the repository directory when `commondir` is
absent, otherwise the path in that file after removing trailing CR and
LF, resolving a relative path against the repository directory.

**REQ-repository-directory-gitfile** (wire): A repository-location file MUST be read as
`gitdir: ` followed by a nonempty path, stripping trailing CR and LF,
with relative paths resolved against the file's containing directory
and absolute paths used directly, accepting at most 1,048,576 bytes.

**REQ-repository-directory-gitfile-target** (behavior): A location file whose resolved
target fails recognition MUST end location resolution with no
repository, without continuing the upward search.

**REQ-repository-directory-gitfile-invalid** (behavior): A present location file with
invalid syntax, excessive length or a non-regular non-directory type
MUST fail discovery or exact opening with corrupt, naming the file.

**REQ-repository-directory-exact** (behavior): Exact opening MUST resolve the caller's
repository directory or location file without searching its parents.

**REQ-repository-directory-walk** (behavior): Discovery without an exact-directory input
MUST search the starting directory then its ancestors, at each level
trying a `.git` file, a recognised `.git` directory, then a recognised
repository in that level itself, stopping at the first recognised
candidate or terminal error.

**REQ-repository-directory-ceilings** (behavior): Discovery MUST stop before inspecting
the nearest strict ancestor that is a ceiling, inspecting the starting
directory even when it is itself listed, and otherwise stopping after
the filesystem root.

**REQ-repository-directory-ceiling-input** (behavior): Directly supplied ceiling paths
MUST replace the host environment snapshot's ceiling list, with absolute paths
canonicalised through symlinks and relative or unresolvable entries
ignored.

**REQ-repository-directory-ceiling-environment** (behavior, refines
REQ-host-like-git-variables): `GIT_CEILING_DIRECTORIES` supplied through
a like-git host environment snapshot MUST be split on the platform path separator
(`:` on Unix), ignoring relative entries, resolving absolute entries
through symlinks until the first empty entry, after which absolute
entries are compared without symlink resolution.

**REQ-repository-directory-filesystem-stop** (behavior): Discovery MUST stop before
inspecting a parent on another filesystem device unless the caller's
resolved across-filesystem option, or otherwise the boolean
`GIT_DISCOVERY_ACROSS_FILESYSTEM` in a like-git host environment snapshot, is true.

**REQ-repository-directory-path-inputs** (behavior, refines REQ-host-like-git-variables):
Directory location resolution MUST use explicit caller inputs ahead
of the corresponding like-git `GIT_DIR`, `GIT_WORK_TREE`,
`GIT_COMMON_DIR` and `GIT_OBJECT_DIRECTORY` values, with relative
input paths resolved against the supplied starting directory.

**REQ-repository-directory-git-dir** (behavior): A selected `GIT_DIR` value MUST select
exact opening semantics, including location-file resolution, with no
upward fallback, ceiling restriction or discovery trust check.

**REQ-repository-directory-common-override** (behavior): A common-directory input MUST
override `commondir` for shared paths, leaving the selected repository
directory responsible for private paths.

**REQ-repository-directory-object-override** (behavior): An object-directory input MUST
replace common `objects/` for both recognition and object storage,
without relocating references, configuration or `shallow`.

**REQ-repository-directory-report** (behavior): Successful discovery MUST yield a
discovery report with absolute normalised paths identifying the same
locations as git's `rev-parse --git-dir --git-common-dir
--show-toplevel --is-bare-repository`, representing the absence of a
worktree as no root rather than as a command failure.

**REQ-repository-directory-worktree-location** (behavior): Worktree-root selection MUST
use, in order, the caller's worktree input or `GIT_WORK_TREE`, no root
when effective `core.bare` is true, effective `core.worktree` resolved
against the repository directory, the directory containing a discovered
`.git`, or the starting directory for an explicit `GIT_DIR` without
another rule; an in-place bare discovery has no inferred root.

**REQ-repository-directory-implicit-worktree** (behavior, refines
REQ-host-like-git-variables): A false `GIT_IMPLICIT_WORK_TREE` from
a like-git host environment snapshot MUST suppress the starting-directory fallback
for an explicit `GIT_DIR`.

**REQ-repository-directory-bare-report** (behavior): The report's bare status MUST be
true exactly when no worktree root was selected and effective
`core.bare` is true, treating an absent setting as true for an in-place
repository or explicit `GIT_DIR`, and false for a discovered `.git`.

**REQ-repository-directory-report-open** (behavior): Opening a discovery report MUST
revalidate its selected paths and formats without searching again,
reapplying the supplied trust rule before local configuration when the
report originated in discovery rather than an explicit location.

## Trust before repository configuration

**REQ-repository-directory-admission-inputs** (structural): Directory opening and creation
MUST take the caller's URL policy function under REQ-carrier-policy and a
supplier of confined file trees rooted at admitted external locations,
alongside the supplied trust rule, making these inputs available
to subsequent configured reference and submodule location resolution.

**REQ-repository-directory-local-path-admission** (behavior): Access to a configured or
environment-selected local root outside the repository directories
MUST first obtain URL-policy consent for the resolved path and its
configuration key and source or environment variable, then apply the
supplied trust rule only when the admitted location is a repository to
open for a caller who did not choose it under REQ-host-trust-exact, then
obtain a confined file tree at that root from the supplier, reporting
url refused, untrusted or outside root for the corresponding rejection,
without accessing its contents before admission or widening an existing
tree.

**REQ-repository-directory-trust-order** (behavior, refines REQ-host-trust): Discovery
MUST apply its trust rule after recognising a candidate but before
reading that candidate's configuration or constructing its parts.

**REQ-repository-directory-ownership** (behavior, refines REQ-host-like-git-trust): The
like-git ownership rule MUST accept ownership of the discovered
worktree root, repository directory and `.git` file, where present,
by the effective user, also accepting the numeric `SUDO_UID` owner
when the effective user is root, or a matching protected
`safe.directory` exception when ownership fails.

**REQ-repository-directory-safe-directory** (behavior): Protected `safe.directory`
values MUST be processed in source order as an exception list: an
empty or valueless entry clears previous exceptions, `*` allows all,
an absolute path, canonicalised, allows that worktree root or bare
directory, and a path ending `/*` allows repositories below it; `.`
names the starting directory, other relative paths and unresolvable
paths add no exception, and pathname expansion follows configuration's
rules.

**REQ-repository-directory-safe-bare** (behavior): The like-git rule MUST apply protected
`safe.bareRepository`, default `all`, to an in-place discovery before
ownership checking: `explicit` refuses it except paths whose last
component is `.git`, or which contain the component sequence
`/.git/worktrees/` or `/.git/modules/`, while `all` permits the
ownership check to proceed.

**REQ-repository-directory-safe-bare-invalid** (behavior): A protected
`safe.bareRepository` value other than `all` or `explicit` MUST fail
discovery with invalid configuration naming its origin only when
consulted for an in-place bare candidate.

**REQ-repository-directory-trust-error** (behavior, refines REQ-host-trust-refused): A
candidate refused by either trust check MUST fail discovery with
untrusted carrying its path and the ownership or bare-policy reason,
without looking for a different repository above it.

## Repository format

**REQ-repository-directory-format-source** (behavior): Repository-format interpretation
MUST read the common `config` itself, without includes or higher-scope
overrides, taking the last `core.repositoryformatversion` and the
extension entries it contains.

**REQ-repository-directory-format-versions** (behavior): Format interpretation MUST
accept versions 0 and 1, treating an absent version as legacy defaults
sha1 and files with extension effects unset, and reject any other
valid signed 32-bit integer version with unsupported format.

**REQ-repository-directory-format-version-invalid** (behavior): A declared
`core.repositoryformatversion` that is not a valid signed 32-bit git
integer MUST fail format interpretation with invalid configuration
naming its file and line.

**REQ-repository-directory-format-v0** (behavior): Version 0 MUST honour `noop`,
`preciousObjects`, `partialClone` and `worktreeConfig`, ignore unknown
extensions, and reject known version-1-only declarations
`objectFormat`, `refStorage`, `compatObjectFormat`,
`relativeWorktrees`, `submodulePathConfig` and `noop-v1` with
unsupported format.

**REQ-repository-directory-format-v1** (behavior): Version 1 MUST reject every extension
outside the supported names in this document with unknown extension
carrying all unimplemented extension names.

**REQ-repository-directory-format-hash** (behavior, refines REQ-repository-open-properties):
The repository hash format MUST be `extensions.objectFormat` when
honoured, accepting exactly `sha1` or `sha256`, and sha1 when absent.

**REQ-repository-directory-format-refs** (behavior, refines REQ-repository-open-properties): The
reference layout MUST be selected by `extensions.refStorage` when
honoured, accepting `files` or `reftable` alone or followed by `://`
and a filesystem-path payload, and files without a payload when absent.

**REQ-repository-directory-ref-uri** (wire): Reference format parsing MUST split at the
first literal `://`, matching the preceding format name exactly and
retaining all following bytes, including an empty payload, without
percent-decoding, URL authority parsing or pathname expansion.

**REQ-repository-directory-ref-root** (behavior): A payload MUST select the reference
storage root by resolving an absolute path directly or a relative path
against the common directory, including an empty payload selecting that
directory, with no payload retaining the default reference locations.

**REQ-repository-directory-ref-environment** (behavior, refines
REQ-host-like-git-variables): Like-git opening and creation MUST honour
`GIT_REFERENCE_BACKEND` with the same format-and-payload grammar,
overriding the configured reference selection after repository-format
admission, unless the caller supplied an explicit reference selection,
without rewriting existing configuration during opening, and failing
an unknown format as unsupported format naming the variable and value.

**REQ-repository-directory-ref-admission** (behavior): Before accessing a payload-selected
root, assembly MUST compare canonical, symlink-free path identities
against the repository directory, common directory and every worktree
root, applying REQ-repository-directory-local-path-admission when the root is outside the
repository and common directories, including a root inside a worktree,
as reference storage rather than a repository to open, without applying
the trust rule to that payload root, while retaining discovery trust
before repository configuration and without treating the backend name
as a transport protocol.

**REQ-repository-directory-ref-confinement** (invariant): Payload-root access MUST retain
the supplied filesystem access boundary, including symlink resolution,
reporting outside root for a symlinked payload root or an escape from
an admitted tree rather than using a payload to widen that tree's
authority, with canonical comparison conferring no access permission.

**REQ-repository-directory-format-bools** (behavior): Honoured `preciousObjects`,
`worktreeConfig`, `relativeWorktrees` and `submodulePathConfig`
declarations MUST use git's configuration boolean interpretation,
defaulting false when absent.

**REQ-repository-directory-format-submodules** (behavior): An honoured true
`submodulePathConfig` MUST select configuration-backed submodule git
directory lookup under [submodules](../worktree/submodules.md), with
false or absent retaining the legacy name-based locations.

**REQ-repository-directory-format-precious** (behavior): An honoured true
`preciousObjects` MUST supply the directory object store's precious
property as specified by [removal](../object/removal.md).

**REQ-repository-directory-format-partial** (behavior): An honoured `partialClone` MUST
record its string value as the promisor remote name, rejecting a
valueless declaration with unsupported format.

**REQ-repository-directory-format-noop** (behavior): Honoured `noop` and `noop-v1`
declarations MUST have no effect beyond format admission.

**REQ-repository-directory-format-compat** (behavior): A declared
`extensions.compatObjectFormat` MUST fail opening with unsupported
format while translation is off, including an otherwise valid
declaration of the other hash format.

**REQ-repository-directory-format-values** (behavior): A recognised extension with an
invalid typed value MUST fail format interpretation with unsupported
format naming that extension and value.

> Refusing compatibility translation is deliberate: git opens such a
> repository. The translation specification supplies its mapping part
> when enabled; this directory contract does not infer such a part.
> Rejecting declared negative versions is stricter than git's legacy
> negative-version handling.
> Git's URI payload is a local directory for both layouts, not a remote
> reference service. Its implementation resolves relative payloads
> against the common directory even in linked worktrees; the native
> configuration documentation instead says `$GIT_DIR`. Command-scope
> `-c extensions.refStorage=...` does not replace the format read from
> common config; `GIT_REFERENCE_BACKEND` does. Native git performs no
> additional destination consent check for an external reference root.
> Native git realpaths a symlinked payload root; the library refuses it
> as outside root. A missing payload root or a store lacking real HEAD
> ends library opening with no repository under REQ-repository-open-head;
> native git can open it and report "No commits yet" instead.
> Explicit caller selection wins over GIT_REFERENCE_BACKEND here;
> native git applies that variable even over `init --ref-format`.

## Parts and linked worktrees

**REQ-repository-directory-object-part** (structural, refines REQ-repository-parts): The object
part MUST be the [directory store](../object/directory.md)
(opened by `gitdir`) over the selected object directory and common
`shallow` (`object/shallow`), supplied with the repository hash format.

**REQ-repository-directory-reference-part** (structural, refines REQ-repository-parts): The
reference part (opened by `gitdir`) MUST compose
[files](../references/files.md) (`stores/reference/files`) over the reference
storage root's `refs/`, `packed-refs` and `logs/`, or
[reftable](../references/reftable.md) (`stores/reference/reftable`) over its
`reftable/`, routing per-worktree names through the selected per-view reference
locations.

**REQ-repository-directory-ref-worktrees** (wire): With a payload, linked private
references MUST occupy `<reference-root>/worktrees/<id>/` under their
layout, replacing only the reference locations in the worktree
directory contract, with registrations, `commondir`, index, operation
state and configuration remaining in the repository directories.

**REQ-repository-directory-ref-lifecycle** (behavior): Worktree registration operations
MUST include the routed private reference locations in their existing
creation and removal guarantees, with ordinary
opening neither creating missing directories nor migrating references,
removal durably deleting routed private storage before deleting its
registration, and prune deleting routed storage only after durable
registration withdrawal, under registry coordination through cleanup.

**REQ-repository-directory-ref-residue** (behavior): Add or prune encountering routed
`worktrees/<id>/` without a registration at common `worktrees/<id>/`
MUST remove that unowned reference residue durably under registry
coordination before reuse, without following symlinks, with a failed
cleanup retaining the path in the storage failure or outcome unknown
result and preventing add from inheriting its references or history.

> Native worktree remove and prune leave payload-routed private storage
> behind; a later add with the same id reuses its references and logs.
> Here registration owns that storage: removal and prune clean it, and
> add discards unregistered residue before claiming a fresh location.

**REQ-repository-directory-config-part** (structural): Directory layout
resolution (`gitdir`) MUST identify common `config` as local scope and,
when `worktreeConfig` is true, the selected directory's `config.worktree` as
worktree scope for Tier 3 `config/file` and `config/*` callers, without
attaching a `config` dependency to Tier 1 `repository`.

**REQ-repository-directory-worktree-settings** (behavior): With a distinct common
directory, location resolution MUST ignore common `core.bare` and
`core.worktree` unless `worktreeConfig` is enabled, in which case
`config.worktree` overlays those common values as git does.

**REQ-repository-directory-registry** (structural, refines REQ-repository-parts): The registry
MUST read linked registrations from common `worktrees/<id>/`, each
entry supplying that view's `HEAD`, `commondir`, backlink `gitdir`
and optional `locked` file, without pruning unavailable worktrees.

**REQ-repository-directory-main-registration** (behavior): Registry reading MUST include
the main worktree when the common directory's effective main-worktree
settings identify one, using `core.worktree` when set or the parent of
a non-bare `.git` directory, sharing the repository's own view.

**REQ-repository-directory-backlink** (wire): A linked registration's `gitdir` MUST be
read as the path to its worktree's `.git` file, stripping trailing
whitespace and resolving a relative path against the registration
directory, with the `.git` file resolving back by the location-file
rule independently of the `relativeWorktrees` boolean.

**REQ-repository-directory-worktree-lock** (behavior): Presence of a registration's
`locked` file MUST report that registration as locked, with its bytes
as the reason, without blocking discovery or opening.

**REQ-repository-directory-registry-readonly** (invariant, refines
REQ-repository-worktree-ops): Directory discovery and opening MUST leave
registration, removal, locking, repair and pruning to the worktree
operations, including when a backlink is stale.

**REQ-repository-directory-other-files** (invariant): Assembly MUST leave `description`,
`info/exclude`, `info/attributes`, `hooks/`, `index`, `FETCH_HEAD`,
`ORIG_HEAD` and operation-state files to their own consumers, without
requiring, interpreting or changing them merely to open a repository.

## Maintenance inquiries

**REQ-repository-directory-prune-inquiry** (behavior): Prune inquiry MUST take the
repository registry and explicit cutoff, enumerate common
`worktrees/<id>/`, and read entry kinds, `locked` presence, `gitdir`
bytes, resolved target and worktree-storage existence, and index
existence and mtime, returning eligible registrations under
REQ-worktree-directory-prune-select and retained reasons under REQ-worktree-directory-prune-report.

**REQ-repository-directory-prune-native-count** (behavior): The inquiry MUST separately
report native pruning candidates: invalid registration directories;
otherwise unlocked registrations with missing, unreadable or empty
`gitdir`; otherwise a missing gitdir target with an index that cannot
be statted or whose mtime is no later than the cutoff, preserving
these read errors as evidence rather than execution permission.

**REQ-repository-directory-prune-inquiry-readonly** (invariant, refines
REQ-object-directory-inquiry-readonly): Prune inquiry MUST retain the common
directory inquiry contract and errors
for unreadable links under REQ-worktree-directory-prune-unknown and report
observations without reserving eligibility or replacing prune's
coordinated recheck.

**REQ-repository-directory-prune-inquiry-endings** (behavior, refines
REQ-object-directory-inquiry-endings): Prune inquiry MUST apply the common inquiry
endings to its counts, registrations and retained reasons, with
per-registration decoding and read errors retained as result data
and failed enumeration remaining an operational storage failure.

> Loose direct-reference eligibility and packed-refs byte size are
> properties of the files reference layout under REQ-reference-files-pack-eligible,
> not quantities derivable from a repository's merged reference list.

## Static advertisements

**REQ-repository-directory-static-open** (structural): Opening for static transport MUST
compose the [static repository view](../transport/static.md) over a
read-by-path tree, using the decoders below in place of directory
enumeration for references and packs, exposing the directory's native
object reading forms rather than a complete enumerable local store,
without applying local-path discovery, registry or configuration
requirements to the remote URL or offering remote object writes.

**REQ-repository-directory-info-refs-decode** (wire): The info/refs decoder MUST accept
LF-terminated `oid TAB name` records with full sha1 or sha256 hex ids
in either case, one format throughout, and an optional immediately
following `oid TAB name^{}` peeled record, yielding distinct reference
values and peeled ids, with empty input an empty listing and no
requirement that received records be sorted.

**REQ-repository-directory-info-refs-invalid** (behavior): Decoding MUST fail as corrupt
for invalid ids or reference names, NUL, missing TAB or final LF,
duplicate names, mixed id widths or an orphan or duplicate peeled
record, carrying file, byte position and offending field rather than
silently dropping a malformed advertisement.

**REQ-repository-directory-info-packs-decode** (wire): The pack advertisement decoder
MUST read `P pack-<hex>.pack LF` records and blank lines under the
supplied hash format, accepting either hex case and a last complete
record without LF, yielding lowercase names and retaining first-seen
distinct pack names, ignoring unrecognised lines as Git's HTTP reader
does, with absent or empty input denoting no advertised packs and the
writer's final blank line accepted.

**REQ-repository-directory-static-decode-endings** (behavior): Advertisement decoding
MUST take explicit finite record, line and total-byte bounds and
cancellation, succeed with the decoded records when grammar and bounds
hold and reads succeed, returning the supplied reference hash format or
inferring it from the first id's width, sha1 for empty input without a
supplied format, and established repository recognition for any valid
info/refs including empty input; failures are corrupt for malformed
refs, mixed inferred widths or bound exhaustion, format mismatch ahead
of corrupt for a reference id's known supplied format disagreement,
cancelled or its supplied input failure, checking invalid local bounds
as invalid static options before cancellation and reading nothing after
cancellation, with failed decoding establishing no recognition.

> These decoders do not replace local reference or pack-inventory authority.
> Remote reading uses them under the static view's observation rules;
> local updating below keeps its existing publication guarantees.
> Strict malformed-reference rejection differs from Git's permissive
> handling of some invalid ids, duplicates and unterminated last lines.

**REQ-repository-directory-static-inputs** (structural): Static advertisement updating
MUST take the repository reference view, actual object source,
directory pack inventory, file tree, force choice and cancellation as
explicit inputs, targeting common `info/refs`, the selected object
directory's `info/packs`, and common `info/rev-cache` cleanup.

**REQ-repository-directory-info-refs** (wire): The info/refs encoder MUST write each
resolved reference under `refs/` in unsigned name-byte order as its
full lowercase same-format id, TAB, full name and LF, excluding HEAD
and other root names, with an empty file for no references.

**REQ-repository-directory-info-refs-peel** (wire): After each reference whose target
is a tag, the encoder MUST write its final non-tag target's full id,
TAB, the same name followed by `^{}` and LF, following every tag
target rather than emitting an intermediate tag id.

**REQ-repository-directory-info-refs-check** (behavior): Generation MUST resolve the
listed references, silently omit dangling symbolic references, and
read the resolved references' actual targets and tag chains,
ending with missing carrying the reference name and missing object
id if any required target is absent, retaining source, reference
resolution and object-link errors instead of omitting that reference
or its required peeled line, without fetching promised objects.

**REQ-repository-directory-info-refs-force** (behavior, refines
REQ-object-directory-info-packs-force): Info/refs updating MUST use the common
advertisement-file equality and force rule over its complete encoded
reference and peeled lines.

**REQ-repository-directory-static-preflight** (behavior): Static updating MUST generate
and validate both complete advertisements and required file-tree
capabilities before publishing either, leaving both old files and
rev-cache unchanged when those checks fail, composing
REQ-object-directory-info-packs and REQ-object-directory-info-packs-order for pack encoding.

**REQ-repository-directory-static-guarantee** (invariant, refines
REQ-operations-guarantee-named): Static updating MUST execute in ordered phases over two
ordered atomic publication steps, info/refs then info/packs, each by
durable temporary-sibling rename under REQ-filesystem-publish-bytes or its
specified unchanged result, followed by atomic rev-cache cleanup,
reporting completed, failed, uncertain and unattempted steps.

**REQ-repository-directory-static-rev-cache** (behavior): A successful update MUST have
removed common `info/rev-cache` if present and made that unlink
durable, with absence an unchanged cleanup step and cleanup failure
retaining the preceding file-publication outcomes.

**REQ-repository-directory-static-readonly-authority** (invariant): Local reference and
object lookup MUST ignore these advertisements as derived output,
retaining reference-store authority and REQ-object-directory-info-packs-read,
without advertisement updating changing objects, refs, marks or ages.

**REQ-repository-directory-static-endings** (behavior): Static updating MUST return an
update summary naming written, unchanged and removed paths when
generation and all required publications and cleanup succeed and
cancellation stays unraised, otherwise ending in missing, corrupt,
storage failure, capability missing, cancelled, outcome unknown or
an error from its required reference, link or source reads, with
initial cancellation checked before storage and uncertain visibility
or durability reported as outcome unknown.

**REQ-repository-directory-static-concurrency** (behavior): Static updating MUST retain
each source and reference listing's observation guarantees without
claiming a cross-file or repository-wide snapshot, completing the
active atomic step's durability after rename before honoring
cancellation between steps.

> Native update-server-info uses the same line encodings, peels a
> tag-of-tag to its final object, preserves equal unforced files and
> removes info/rev-cache. It can update info/packs even when generating
> info/refs fails. Checking both before either publication is stronger;
> a later I/O failure still leaves the reported completed prefix.
> No advertisement is implicitly updated by repacking or collection.

## Creation on disk

**REQ-repository-directory-create-defaults** (behavior): Directory creation MUST select
the caller's explicit hash format, else like-git `GIT_DEFAULT_HASH`,
else `init.defaultObjectFormat`, else sha1; and the caller's explicit
reference selection, else like-git `GIT_REFERENCE_BACKEND`, else
`GIT_DEFAULT_REF_FORMAT`, else `init.defaultRefFormat`, else files,
using only supplied host environment and configuration inputs and the
configuration interpretation below, with the backend variable parsed under
REQ-repository-directory-ref-environment.

**REQ-repository-directory-create-default-config** (behavior): Like-git creation MUST
read format defaults from supplied non-repository configuration scopes
with permitted includes, processing entries in source order: a known
`init.defaultObjectFormat` or `init.defaultRefFormat` sets its default,
an unknown string clears that default and emits a warning datum naming
the key, origin and value, and true `feature.experimental` sets
reftable only while no reference default is set.

**REQ-repository-directory-create-default-invalid** (behavior): Creation MUST fail an
unknown explicitly selected format or consulted `GIT_DEFAULT_HASH`,
`GIT_DEFAULT_REF_FORMAT` or `GIT_REFERENCE_BACKEND` format as
unsupported format naming the input and value, accepting only sha1 or
sha256 for hashes and files or reftable for bare reference defaults,
and fail valueless default-format configuration or invalid typed
configuration as invalid configuration with its source, validating
`GIT_DEFAULT_REF_FORMAT` before a backend override when no explicit
caller reference selection bypasses the environment defaults.

> Native init reads and validates GIT_DEFAULT_REF_FORMAT before applying
> GIT_REFERENCE_BACKEND, even when the latter would replace it. Unknown
> init.default*Format strings warn and fall back; they are not fatal.
> feature.experimental supplies reftable when no valid reference
> default has been selected at that point in configuration traversal.

**REQ-repository-directory-create-branch** (behavior): Creation given an initial
branch MUST enforce structural reference-name framing, the `refs/heads/`
prefix, physical `.git` metadata/files-layout safety, and any caller-supplied
opt-in reference validator (such as `policy/refpolicy`), failing with invalid
name before making any file when the branch name is rejected.

**REQ-repository-directory-create-input** (behavior): Contradictory initial format or
bare settings, or optional files with absolute, escaping or
part-owned paths, MUST fail creation with invalid repository input.

**REQ-repository-directory-create-directories** (wire): Creation MUST populate empty
`objects/info/` and `objects/pack/`, plus `refs/heads/` and `refs/tags/`
at the selected reference root for files, or `reftable/` there and
recognition `refs/` at the repository directory for reftable.

**REQ-repository-directory-create-ref-payload** (behavior): Creation with a payload MUST
include its reference destination in the owned destination set,
admitting an absent or empty destination after path-policy checks,
staging every reference write and installing external reference
storage durably before the repository's final recognition move, with
the owned-destination cleanup and no-overwrite rules applying to it.

**REQ-repository-directory-create-ref-alias** (behavior): Creation MUST reject payload
destinations whose reference files collide with recognition stubs or
other repository parts as invalid repository input before writing,
including a files payload resolving to the common directory.
Reftable payloads resolving to common, including `reftable://`, are
admitted because their tables do not collide with recognition stubs.

**REQ-repository-directory-ref-head-stub** (wire): A dummy recognition HEAD MUST encode
exactly `ref: refs/heads/.invalid` followed by LF, remaining outside
reference membership wherever real references occupy another store.

**REQ-repository-directory-create-ref-stubs** (wire): With a payload, creation MUST put
recognition `HEAD` under REQ-repository-directory-ref-head-stub and
`refs/heads` containing `repository uses alternate refs storage` and LF
in the repository directory, in place of ordinary recognition files,
with the real initial HEAD written at the selected reference location.

**REQ-repository-directory-ref-worktree-stubs** (wire): Adding a linked view with a
payload MUST write its registration's dummy HEAD under
REQ-repository-directory-ref-head-stub and dummy `refs/heads` as
`this worktree stores references in `, the
payload, `/worktrees/`, the registration id and LF, leaving those stubs
outside reference membership and using the routed private store, with
reftable also writing a dummy HEAD under REQ-repository-directory-ref-head-stub and
`refs/heads` containing `this repository uses the reftable format` and
LF at `<reference-root>/worktrees/<id>/`, accepted and ignored as values
on reads under REQ-reftable-dummy-files.

> Native init takes a URI through `GIT_REFERENCE_BACKEND`, not through
> `--ref-format`. It requires an existing payload directory. Creation
> here owns and can create that destination under its usual staging
> contract. Native files init with `files://` or `files://.` partially
> writes the repository before failing because `refs/heads` is a
> directory where it tries to put the alternate-storage stub. The
> collision is refused before writes here. An external reference root
> is installed as unrecognised content, not as another repository.

**REQ-repository-directory-create-alternates** (wire): Creation with alternate
directories MUST write staged `objects/info/alternates` through
REQ-object-directory-alternates-write before population and publication, resolving
relative inputs against the final object directory and making that
file durable with the remaining initial state.

**REQ-repository-directory-create-adoption** (behavior): Creation with an adoption
source MUST import every regular file below the source object
directory (using a verified hard link when permitted or a byte copy
preserving mtime, retaining marks, ages and validated index-to-pack
trailer associations under REQ-object-directory-listing without implicitly
inflating or rehashing objects) inside owned staging before
population, merge inherited alternates after explicitly supplied
entries with canonical duplicates removed, and include every adopted
file in the owned-path tracking and final durability work, retaining
adoption errors as creation failures.

**REQ-repository-directory-adoption-admission** (behavior): Adoption MUST refuse a
source whose declared hash format differs as inconsistent parts,
a symlink object directory or descendant as invalid repository input,
and ownership rejected by the supplied trust policy as untrusted,
before publication, revalidating source file identity, type and size
across copying or linking and failing changed sources as storage
failure rather than publishing an unchecked mixed image.

**REQ-repository-directory-adoption-endings** (behavior): Creation with adoption MUST
retain creation's cancellation, atomic recognition and residue rules,
succeed when source admission, finite copying, pack metadata checks
and publication succeed, otherwise return corrupt, inconsistent parts,
untrusted or the creation and file-tree errors with source and staged
paths, releasing source handles on every ending and never copying
references or HEAD as part of object adoption.

**REQ-repository-directory-create-head** (wire, refines REQ-repository-create-state): Files
creation MUST initialize its staged reference root's HEAD as `ref: `,
the initial branch and newline, without writing that branch, with
population's HEAD updates replacing this initial value before
publication.

**REQ-repository-directory-create-table** (wire, refines REQ-repository-create-state): Reftable
creation MUST publish an initial table containing only symbolic
`HEAD` to the initial branch, with update index 1, named by
`reftable/tables.list` according to the reftable specification.

**REQ-repository-directory-create-dummies** (wire): Without a payload, reftable creation
MUST write dummy `HEAD` under REQ-repository-directory-ref-head-stub, and
`refs/heads` as `this repository uses the reftable format` and newline.

**REQ-repository-directory-create-config** (wire, refines REQ-repository-create-state): Initial
`config` MUST contain the supplied initial values plus
`core.repositoryformatversion=0` for sha1/files without version-1
extensions, otherwise 1, `extensions.objectFormat=sha256` for sha256,
and `extensions.refStorage=reftable` for reftable without a payload,
or `extensions.refStorage=<format>://<payload>` for either layout with
a payload, using version 1 and final rather than staging-relative path
identities.

**REQ-repository-directory-create-submodule-config** (behavior): Like-git creation MUST
translate true `init.defaultSubmodulePathConfig` into format version 1
and `extensions.submodulePathConfig=true`, unless the caller supplied
an explicit extension choice, without enabling it merely on opening.

**REQ-repository-directory-create-bare** (wire): Creation MUST write
`core.bare=true` (with no `core.worktree`) for bare initialization and
`core.bare=false` (plus `core.worktree` when the main worktree root is separate
from the Git directory's parent) when initialized with a main-worktree layout.

**REQ-repository-directory-create-filemode** (wire): Creation MUST write `core.filemode`
as the boolean supplied by the caller's resolved filesystem
capabilities, true when executable-bit changes are reliable, including
new regular files not acquiring an unsolicited executable bit, and
false otherwise.

**REQ-repository-directory-create-symlinks** (wire): Creation MUST write
`core.symlinks=false` when the resolved filesystem capabilities report
no symlink support, otherwise leaving any supplied initial value
unchanged and omitting the key when none was supplied.

**REQ-repository-directory-create-ignorecase** (wire): Creation MUST write
`core.ignorecase=true` when the resolved filesystem capabilities report
case-insensitive names, otherwise leaving any supplied initial value
unchanged and omitting the key when none was supplied.

**REQ-repository-directory-create-precompose** (wire): Creation MUST retain an initial
`core.precomposeunicode` value when supplied, otherwise writing the
resolved Unicode-composition probe's boolean when that probe applies
and succeeded, true when composed and decomposed names identify the
same file and false otherwise, omitting the key without such a result.

> Native git always writes filemode. Its symlink and case probes write
> only false and true respectively. The Unicode probe applies on macOS,
> writes either boolean when successful and honours an existing setting;
> Linux git has no such probe and does not add that key.

**REQ-repository-directory-create-log-setting** (wire): Creation MUST omit
`core.logallrefupdates` unless supplied in the initial configuration.

**REQ-repository-directory-create-extra-files** (wire): Creation MUST place optional
caller-supplied non-part files, including hook files and `info/exclude`,
with their supplied contents and modes, without loading a template.

**REQ-repository-directory-create-stage** (invariant, refines REQ-repository-create-order): All
initial and population files and their directory entries MUST be made
durable in creation-owned staging before the final atomic publication
move, including the worktree root, separate git directory and selected
recursive submodule destinations for populated creation.

**REQ-repository-directory-create-stage-head** (invariant, refines
REQ-repository-create-order): Creation-owned staging MUST remain
unrecognisable to independent openers throughout population, with the
recognition signature installed only after all population changes are
durable, then made durable before the final recognition move.

**REQ-repository-directory-create-publish** (invariant): Each creation publication MUST
leave
any concurrently installed repository or nonempty destination intact,
reporting repository exists for a repository and location occupied for
a nonempty unrelated destination, rather than merging or overwriting
its contents.

**REQ-repository-directory-create-cleanup** (behavior): Creation abandoned before a
successful final move, including on a failed final move, MUST remove
its private staging contents and owned creation-written unrecognised
content before ending unless removal fails, preserving
pre-existing empty destination roots and unrelated or subsequently
changed final content under explicit residue cleanup's ownership rules.

**REQ-repository-directory-create-cleanup-failure** (behavior): Failure to remove an
abandoned staging or owned final content MUST end creation with
storage failure
carrying every retained path and the error that abandoned creation,
without making an incomplete population recognizable; a completed
staged repository can remain recognizable only at its staging path.

**REQ-repository-directory-create-atomic-required** (behavior): Creation MUST refuse
before population with storage failure naming the destinations and
missing capability when storage cannot atomically rename the complete
recognition-bearing directory into place; this is a capability check,
with publication order separately governed by
REQ-repository-directory-populate-publication.

**REQ-repository-directory-create-durable** (invariant): Creation MUST make the final
directory name durable before returning success.

**REQ-repository-directory-create-unknown** (behavior): A creation whose final move may
have taken effect but whose durability cannot be established MUST
report outcome unknown carrying the destination path.

**REQ-repository-directory-create-late-cancel** (behavior): Cancellation observed after
the final move MUST leave creation completing its durability work,
ending in success when durability is established and outcome unknown
otherwise, rather than reporting an unchanged failed creation.

> Git's `init --bare` adds description, fourteen sample hooks and
> `info/exclude` from its default template. This create adds only
> caller-supplied extras. Git's non-bare `init` also unconditionally sets
> `core.logallrefupdates=true`; here directory initialization writes `core.bare=false`
> when initialized with a main-worktree layout while keeping
> `core.logallrefupdates` and template copying as explicit caller or porcelain
> compositions.
> Git reinitialises an existing repository; create refuses it.
> Atomic whole-directory publication and mandatory durability are
> stronger than git init's individual writes. A nonempty unrelated
> directory obstructs publication; creation does not adopt its files.

### Populated directory creation

**REQ-repository-directory-populate-ownership** (behavior): Populated creation MUST
reserve its destination set before population, refusing an existing
repository as repository exists and other nonempty destinations as
location occupied, with escaping, overlapping or aliased ownership
claims refused as invalid repository input except declared child
destinations within their owning parent's staging.

**REQ-repository-directory-populate-paths** (invariant): Staged repository parts MUST
route all population writes to their staged locations, retaining final
path identities for `.git`, `commondir`, backlinks and `core.worktree`
so that publication leaves no link pointing at a temporary name.

**REQ-repository-directory-populate-private-head** (invariant): Population's logical
HEAD MUST remain available to its private staged view without exposing
the native recognition HEAD at an independently openable staging
root until the completed population is durable.

**REQ-repository-directory-populate-publication** (invariant): The final move MUST be
the single recognition point for the entire destination set, including
exact opens of a separate git directory and child repositories, by
first durably installing each non-repository destination, including
worktrees whose `.git` files point into the absent final git directory,
then atomically installing that complete directory with child
repository storage nested inside it; an in-place worktree instead
publishes its complete containing root in that final move.

**REQ-repository-directory-populate-observers** (behavior): Independent exact openers of
an unoccupied destination during population MUST find either absence
or no repository until publication, and the complete populated
repository afterward, without access to creation's private staged view.

**REQ-repository-directory-populate-crash** (invariant): A crash before publication MUST
leave no recognizable repository at an owned final destination, with
any retained staging and unrecognised content at owned final
destinations eligible for explicit residue cleanup rather than adoption,
including worktrees whose location files point at absent storage;
a crash after durable publication
leaves the complete population, and uncertain publication durability
retains creation's outcome unknown ending.

### Creation and residue cleanup

**REQ-repository-directory-create-container** (invariant): Creation MUST stage initial
repository contents in a private temporary directory or before installing
the final `HEAD` recognition file, never exposing an incomplete repository
as recognisable before all initial subdirectories (`objects`, `refs`),
configuration and initial references are written and synced.

**REQ-repository-directory-create-residue-cleanup** (behavior): Explicit residue cleanup or
failed creation rollback MUST remove only directories and files created by
the failed creation attempt before `HEAD` recognition, refusing to remove
an already recognisable repository as creation cleanup refused and
preserving any pre-existing parent or worktree files.

**REQ-repository-directory-create-residue-guarantee** (invariant, refines
REQ-operations-guarantee-named): Residue cleanup MUST execute in ordered phases over atomic
unlinks and empty-directory removals with containing-directory sync,
returning removed, preserved and failed paths, with uncertain durability
reported as outcome unknown and
a repeated request treating already absent owned entries as complete.

**REQ-repository-directory-create-residue-endings** (behavior): Residue cleanup MUST
succeed when ownership checks pass, reads and durable removals succeed
and cancellation stays unraised, otherwise ending only in creation
cleanup refused, capability missing, storage failure, cancelled or
outcome unknown, checking initial input validity before cancellation
and cancellation before storage, with no deletion on admission failure.

> Separate-git-dir is an owned destination, not permission to populate
> an existing external directory. Worktree roots can be installed first:
> their location files resolve to no repository until the final git
> directory appears. Its rename publishes recognition of the entire
> set without a multi-root rename. Child git directories live beneath
> that directory, with child worktrees installed first as needed.
> Opening stays read-only and never cleans abandoned owned content.
> Owned-path tracking distinguishes creation-written paths from
> later additions; a dangling .git alone does not authorize deleting a
> worktree's contents. Private staging contents need no entry manifest.
> Cleanup can discard a completed repository still inside its private
> container and remove that container after final publication, leaving
> the published repository untouched. Preserved additions can keep an
> unrecognised final root nonempty. The advisory process lock, unlike
> an existence-only marker, releases on process death. Directory trees
> on local filesystems state that capability.
> Native Git removes early failed clones but retains the repository
> after checkout failure, including a required smudge filter failure.
> Discarding the entire failed population here is deliberately stronger.

## Reference format migration

On a directory-backed repository, reference format migration stages a
destination store in a fresh `ref_migration.XXXXXX` directory inside the
repository directory, copies references and optional history via
REQ-reference-migrate-copy, and atomically switches the
repository's reference storage format.

**REQ-repository-directory-migrate-inputs** (structural): Directory reference-format migration
MUST take the opened directory repository, the target layout (`files` or
`reftable`), whether history is migrated or dropped, a dry-run choice,
finite lock wait bounds and cancellation as explicit values.

**REQ-repository-directory-migrate-refused** (behavior): Directory reference-format migration
MUST fail with migration refused, before any change, when the target layout
is the repository's current layout or is unknown, or when REQ-repository-directory-registry
lists any linked worktree.

**REQ-repository-directory-migrate-dry-run** (behavior): A dry-run migration MUST stage the
destination store in a fresh directory named `ref_migration.` plus six
random characters inside the repository directory, populate it via
REQ-reference-migrate-copy, and end with that directory's path as data, leaving
the repository's active store and configuration unchanged and the staged
directory in place.

**REQ-repository-directory-migrate-switch** (behavior): A non-dry-run migration MUST stage and
populate a fresh `ref_migration.` plus six random characters directory inside
the repository directory via REQ-reference-migrate-copy, remove the current store's
reference and reflog files, move the new store's files into their place
(installing or removing `reftable`'s recognition stubs as appropriate),
record the target layout in common `config` (`extensions.refStorage` and
`core.repositoryFormatVersion`), remove the emptied staging directory, and
make the moved store files, recognition stubs, `config` replacement, and
parent-directory updates crash-durable before returning.

**REQ-repository-directory-migrate-guarantee** (invariant, refines REQ-operations-guarantee-named):
Directory reference-format migration MUST execute in ordered phases over the
copy, the removal of the old store, the move and the configuration change,
reporting on a failure after the copy the staging directory still holding
the migrated references.

**REQ-repository-directory-migrate-exclusion** (invariant): Directory reference-format
migration MUST hold the layouts' shared coordination exclusion from before
reading the current store until after the format change, so that no library
batch observes or changes either store meanwhile.

**REQ-repository-directory-migrate-outcomes** (behavior): Directory reference-format migration
that ends MUST end in success or migration refused, unsupported format,
invalid configuration, configuration conflict, lock held, corrupt, storage
failure, outcome unknown, cancelled, or a retained error kind of
REQ-reference-migrate-copy, each only when its defined cause is encountered,
checking unknown target layout before initial cancellation and initial
cancellation before inspecting storage.

**REQ-repository-directory-migrate-live** (behavior): Directory reference-format migration
MUST succeed when the target layout is known and distinct from the current
layout, REQ-repository-directory-registry lists no linked worktree, the proposed repository
format has no inadmissible extensions, required locks are acquired within
their bounds, REQ-reference-migrate-copy meets REQ-reference-live-migrate, storage,
common `config` editing and durability demands succeed, and cancellation
stays unraised.

> `refs migrate --ref-format=<format> [--no-reflog] [--dry-run]`.
> Git refuses a repository with worktrees and the current format, and leaves
> concurrent writers to the user; the coordination exclusion here orders
> library writers only. A dry run reports `.git/ref_migration.XXXXXX`;
> the real run sets `extensions.refStorage`; `--no-reflog` leaves no history.

## Opening and endings

**REQ-repository-directory-open-success** (behavior, refines REQ-repository-open-properties):
Successful opening MUST yield the parts at the selected paths, with
the decoded hash format, reference layout and selected view.

**REQ-repository-directory-open-reads** (behavior): Opening MUST read the location and
common-directory records, format configuration, selected reference
store's `HEAD`, configuration sources and registry metadata, and the
metadata required by each part's own opening contract, without a
whole-object integrity scan or resolving unborn `HEAD` to an object,
reporting a missing payload root or absent real reference-store HEAD
as no repository after admission, without creating that root or
substituting a recognition stub for the missing reference.

**REQ-repository-directory-open-head-signature-only** (invariant): Opening a recognised
repository MUST NOT validate its `HEAD` reference value beyond the
recognition signature.

**REQ-repository-directory-open-format-mismatch** (behavior, refines
REQ-repository-open-mismatch): A hash-format disagreement established from
other part records MUST fail opening with inconsistent parts.

**REQ-repository-directory-readonly** (invariant, refines REQ-repository-open-readonly):
Discovery and opening MUST create no locks, refresh no ages, repair
no records and perform no storage writes, including on read-only
storage or after an interrupted native operation.

**REQ-repository-directory-discover-outcomes** (behavior): Discovery that ends MUST end
in a report or no repository, corrupt, invalid configuration,
unsupported format, unknown extension, untrusted, storage failure or
cancelled, each only when its defined cause is encountered.

**REQ-repository-directory-open-outcomes** (behavior, refines REQ-repository-open-outcomes):
Opening that ends MUST end in success or no repository, inconsistent
parts, corrupt, invalid configuration, unsupported format, unknown
extension, untrusted for a discovery-derived location, storage failure
or cancelled, or url refused or outside root from payload admission,
each only when its defined cause is encountered.

**REQ-repository-directory-create-outcomes** (behavior, refines
REQ-repository-create-outcomes): Creation that ends MUST end in success or
repository exists, location occupied, invalid name, invalid repository
input, invalid configuration, unsupported format, storage failure,
capability missing, cancelled, outcome unknown, or url refused or
outside root from payload admission, each only when its defined cause
is encountered, or an initial assembly, adoption, initial-reference or population
dependency's retained error kind, including reference publication denied,
retaining owned-residue and cleanup guarantees on failure
before publication.

**REQ-repository-directory-errors-data** (behavior): Errors defined here MUST be
distinguishable from other error kinds and carry the path and offending
version, extension, value or input responsible for the failure, with
location occupied carrying the obstructed destination path.

**REQ-repository-directory-error-causes** (behavior): Location resolution MUST classify
missing signatures or exhausted search as no repository, malformed
location metadata as corrupt, failed storage access as storage
failure, and configuration syntax errors as invalid configuration.

**REQ-repository-directory-cancel-first** (behavior, refines REQ-repository-cancel): Discovery,
opening and creation begun with cancellation raised MUST return
cancelled before inspecting storage.

**REQ-repository-directory-format-before-parts** (behavior): Opening MUST validate the
repository format before opening its parts.

**REQ-repository-directory-discover-live** (behavior): Discovery MUST succeed when the
bounded walk reaches a recognised trusted repository with admitted
format and decodable location configuration, required reads succeed,
and cancellation stays unraised.

**REQ-repository-directory-open-live** (behavior): Opening MUST succeed when location,
trust, format and payload admission pass, the parts meet their opening
conditions, their formats agree, and cancellation stays unraised.

**REQ-repository-directory-create-live** (behavior): Empty creation MUST succeed with
valid inputs at an absent or empty destination when payload admission
passes and storage provides atomic installation
without replacing a repository,
the governing creation and initial-reference operations meet their success
conditions including any selected reference publication admission, all required
durability demands succeed and cancellation stays unraised.

**REQ-repository-directory-termination** (behavior): Each directory operation MUST end
when its finite inputs and storage demands are answered and records it
uses eventually stop changing.

## Interoperation

**REQ-repository-directory-native-files** (wire): Every native-format file creation
writes MUST be readable by the pinned Git oracle for the selected hash format and
reference layout.

**REQ-repository-directory-native-leftovers** (behavior): Opening MUST tolerate native
`index.lock`, `gc.pid`, `COMMIT_EDITMSG`, absent `logs/`, absent
`packed-refs` and unrelated temporary files without treating them as
missing parts or clearing them.

> Discovery's absolute report paths compare to native output after
> resolving its relative paths against the invocation directory.
> Bare repositories require querying `--is-bare-repository` separately:
> git stops at `--show-toplevel` because there is no worktree.
